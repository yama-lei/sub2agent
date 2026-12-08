// Package netproxy provides a lightweight loopback HTTP-to-SOCKS5 proxy bridge.
//
// Claude Code (Bun runtime) only accepts http:// and https:// proxies and fails
// with UnsupportedProxyProtocol on socks5:// (learned from yetone/magpie).
// When a leased account has a socks5:// proxy URL, sub2agentd starts a loopback
// HTTP proxy bridge and passes http://127.0.0.1:<port> to the sandboxed CLI.
package netproxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"
)

// Bridge exposes an HTTP proxy on 127.0.0.1 that tunnels requests over SOCKS5.
type Bridge struct {
	ln  net.Listener
	srv *http.Server
	url string
}

// MaybeWrap returns proxyURL unchanged if it is empty or already http/https.
// If proxyURL is socks5:// or socks5h://, it starts a loopback HTTP bridge.
func MaybeWrap(proxyURL string) (effectiveURL string, cleanup func(), err error) {
	noop := func() {}
	if proxyURL == "" {
		return "", noop, nil
	}
	u, err := url.Parse(proxyURL)
	if err != nil {
		return "", noop, fmt.Errorf("invalid proxy url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "http" || scheme == "https" {
		return proxyURL, noop, nil
	}
	if scheme != "socks5" && scheme != "socks5h" {
		return "", noop, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
	}
	b, err := StartSOCKS5Bridge(u)
	if err != nil {
		return "", noop, err
	}
	return b.URL(), b.Close, nil
}

// StartSOCKS5Bridge starts a loopback HTTP proxy backed by the given SOCKS5 URL.
func StartSOCKS5Bridge(u *url.URL) (*Bridge, error) {
	var auth *proxy.Auth
	if u.User != nil {
		pw, _ := u.User.Password()
		auth = &proxy.Auth{User: u.User.Username(), Password: pw}
	}
	dialer, err := proxy.SOCKS5("tcp", u.Host, auth, &net.Dialer{Timeout: 15 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("socks5 dialer: %w", err)
	}
	ctxDialer, ok := dialer.(proxy.ContextDialer)

	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if ok {
			return ctxDialer.DialContext(ctx, network, addr)
		}
		return dialer.Dial(network, addr)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{DialContext: dial, Proxy: nil}
	b := &Bridge{
		ln:  ln,
		url: "http://" + ln.Addr().String(),
	}
	b.srv = &http.Server{
		ReadHeaderTimeout: 15 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				handleConnect(w, r, dial)
				return
			}
			handleHTTP(w, r, tr)
		}),
	}
	go func() { _ = b.srv.Serve(ln) }()
	return b, nil
}

func (b *Bridge) URL() string { return b.url }
func (b *Bridge) Close()      { _ = b.srv.Close(); _ = b.ln.Close() }

func handleConnect(w http.ResponseWriter, r *http.Request, dial func(context.Context, string, string) (net.Conn, error)) {
	dst, err := dial(r.Context(), "tcp", r.Host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		dst.Close()
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	clientConn, _, err := hj.Hijack()
	if err != nil {
		dst.Close()
		return
	}
	_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	go func() {
		defer dst.Close()
		defer clientConn.Close()
		_, _ = io.Copy(dst, clientConn)
	}()
	go func() {
		defer dst.Close()
		defer clientConn.Close()
		_, _ = io.Copy(clientConn, dst)
	}()
}

func handleHTTP(w http.ResponseWriter, r *http.Request, tr *http.Transport) {
	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
