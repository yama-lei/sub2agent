package netproxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/net/proxy"
)

// ErrBlocked is returned for a destination the egress policy refuses.
var ErrBlocked = errors.New("egress blocked: destination is not allowed")

// Egress is a session's only route to the network: an HTTP proxy (CONNECT
// and absolute-form requests) on a unix socket that the sandbox binds and
// exposes to the CLI on its own loopback. It refuses loopback, private,
// link-local (cloud metadata), CGNAT and other non-public destinations, and
// dials the address it checked, so DNS rebinding cannot swap in another.
// With an upstream (the account's proxy, or the host's), traffic leaves
// through it.
type Egress struct {
	lns          []net.Listener
	srv          *http.Server
	allowPrivate bool
	// allow, when set, limits which hosts (name without port) are reachable.
	allow    func(host string) bool
	upstream *url.URL
	socks    proxy.ContextDialer
	lookup   func(ctx context.Context, host string) ([]netip.Addr, error)
}

// StartEgress serves the egress proxy on socketPath. upstream may be "",
// http(s):// or socks5(h)://. allowPrivate turns the address policy off
// (sandbox.block_private_net = false).
func StartEgress(socketPath, upstream string, allowPrivate bool) (*Egress, error) {
	return StartEgressFiltered(socketPath, upstream, allowPrivate, nil)
}

// StartEgressFiltered is StartEgress limited to the hosts allow accepts; a
// nil allow accepts every host the address policy does.
func StartEgressFiltered(socketPath, upstream string, allowPrivate bool, allow func(host string) bool) (*Egress, error) {
	e, err := newEgress(upstream, allowPrivate)
	if err != nil {
		return nil, err
	}
	e.allow = allow
	_ = os.Remove(socketPath)
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(socketPath, 0o600)
	tr := &http.Transport{DialContext: e.Dial, Proxy: nil, ForceAttemptHTTP2: false}
	e.srv = &http.Server{
		ReadHeaderTimeout: 15 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				handleConnect(w, r, e.Dial)
				return
			}
			if !r.URL.IsAbs() {
				http.Error(w, "proxy requests only", http.StatusBadRequest)
				return
			}
			r.Header.Del("Proxy-Authorization")
			r.Header.Del("Proxy-Connection")
			handleHTTP(w, r, tr)
		}),
	}
	e.serve(ln)
	return e, nil
}

// Client is an HTTP client whose connections leave the way a session's do:
// through upstream (the account's proxy) when one is set, and, unless
// allowPrivate, never to a non-public address. The server's own requests
// for an account (sign-in, token renewal) go through it, so the vendor
// sees them come from the address the account's sessions use.
func Client(upstream string, allowPrivate bool, timeout time.Duration) (*http.Client, error) {
	e, err := newEgress(upstream, allowPrivate)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{DialContext: e.Dial, Proxy: nil, ForceAttemptHTTP2: true,
		TLSHandshakeTimeout: 15 * time.Second, IdleConnTimeout: 30 * time.Second}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}

func newEgress(upstream string, allowPrivate bool) (*Egress, error) {
	e := &Egress{allowPrivate: allowPrivate, lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}}
	if upstream != "" {
		u, err := url.Parse(upstream)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("invalid upstream proxy url")
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https":
			e.upstream = u
		case "socks5", "socks5h":
			var auth *proxy.Auth
			if u.User != nil {
				pw, _ := u.User.Password()
				auth = &proxy.Auth{User: u.User.Username(), Password: pw}
			}
			d, err := proxy.SOCKS5("tcp", u.Host, auth, &net.Dialer{Timeout: 15 * time.Second})
			if err != nil {
				return nil, fmt.Errorf("socks5 dialer: %w", err)
			}
			cd, ok := d.(proxy.ContextDialer)
			if !ok {
				return nil, errors.New("socks5 dialer lacks DialContext")
			}
			e.socks = cd
		default:
			return nil, fmt.Errorf("unsupported upstream proxy scheme %q", u.Scheme)
		}
	}
	return e, nil
}

func (e *Egress) serve(ln net.Listener) {
	e.lns = append(e.lns, ln)
	go func() { _ = e.srv.Serve(ln) }()
}

// ListenTCP adds a 127.0.0.1 listener and returns its proxy URL. Only for
// engine "none", where the CLI shares the host network and policy is
// advisory: nothing stops it from connecting directly.
func (e *Egress) ListenTCP() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	e.serve(ln)
	return "http://" + ln.Addr().String(), nil
}

// Close stops the proxy.
func (e *Egress) Close() {
	_ = e.srv.Close()
	for _, ln := range e.lns {
		_ = ln.Close()
	}
}

// Dial connects to addr (host:port) if the policy allows it.
func (e *Egress) Dial(ctx context.Context, _, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if e.allow != nil && !e.allow(strings.TrimSuffix(strings.ToLower(host), ".")) {
		return nil, fmt.Errorf("%w: %s is not on this environment's host list", ErrBlocked, host)
	}
	target := addr
	if !e.allowPrivate {
		if blockedName(host) {
			return nil, fmt.Errorf("%w: %s", ErrBlocked, host)
		}
		if ip, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
			if !PublicAddr(ip) {
				return nil, fmt.Errorf("%w: %s", ErrBlocked, ip)
			}
		} else {
			lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			ips, lerr := e.lookup(lctx, host)
			cancel()
			for _, ip := range ips {
				if !PublicAddr(ip) {
					return nil, fmt.Errorf("%w: %s resolves to %s", ErrBlocked, host, ip)
				}
			}
			switch {
			case lerr == nil && len(ips) > 0 && e.upstream == nil && e.socks == nil:
				target = net.JoinHostPort(ips[0].Unmap().String(), port)
			case lerr != nil && e.upstream == nil && e.socks == nil:
				return nil, lerr
			}
			// With an upstream the name is resolved there; a local
			// failure (split DNS, a filtered resolver) is not a refusal.
		}
	}
	switch {
	case e.socks != nil:
		return e.socks.DialContext(ctx, "tcp", target)
	case e.upstream != nil:
		return e.connectVia(ctx, target)
	default:
		var d net.Dialer
		return d.DialContext(ctx, "tcp", target)
	}
}

// connectVia opens a CONNECT tunnel to addr through the HTTP upstream.
func (e *Egress) connectVia(ctx context.Context, addr string) (net.Conn, error) {
	u := e.upstream
	hostport := u.Host
	if u.Port() == "" {
		if strings.EqualFold(u.Scheme, "https") {
			hostport = net.JoinHostPort(u.Hostname(), "443")
		} else {
			hostport = net.JoinHostPort(u.Hostname(), "80")
		}
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", hostport)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(u.Scheme, "https") {
		tc := tls.Client(conn, &tls.Config{ServerName: u.Hostname()})
		if err := tc.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, err
		}
		conn = tc
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	req := "CONNECT " + addr + " HTTP/1.1\r\nHost: " + addr + "\r\n"
	if u.User != nil {
		pw, _ := u.User.Password()
		req += "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+pw)) + "\r\n"
	}
	if _, err := conn.Write([]byte(req + "\r\n")); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		conn.Close()
		return nil, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		conn.Close()
		return nil, fmt.Errorf("upstream proxy refused CONNECT %s: %s", addr, resp.Status)
	}
	_ = conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64 can reach any IPv4
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"), // 6to4 embeds an IPv4
}

// PublicAddr reports whether ip is a public unicast internet address.
func PublicAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() ||
		ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

func blockedName(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if h == "localhost" || h == "metadata" || h == "metadata.google.internal" {
		return true
	}
	for _, suf := range []string{".localhost", ".local", ".internal", ".home.arpa", ".lan"} {
		if strings.HasSuffix(h, suf) {
			return true
		}
	}
	return false
}

// PublicDialer is the egress policy as a dial function: public addresses
// only, through upstream when it is set.
func PublicDialer(upstream string) (func(ctx context.Context, network, addr string) (net.Conn, error), error) {
	e, err := newEgress(upstream, false)
	if err != nil {
		return nil, err
	}
	return e.Dial, nil
}
