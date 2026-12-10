package client

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	neturl "net/url"
	"strings"

	"github.com/bayma888/sub2agent/internal/config"
)

// The messages here are what a person sees when sub cannot start a session;
// each says what is wrong and the command that fixes it.

func configName(path string) string {
	if path == "" {
		return "your config file"
	}
	return path
}

// checkConfigured fails before any network or terminal work when no API key
// is configured: the server always requires one, and the built-in loopback
// address only makes sense on the server's own host.
func checkConfigured(cfg config.ClientConfig, path string) error {
	if strings.TrimSpace(cfg.Token) != "" {
		return nil
	}
	return fmt.Errorf(`not set up yet: %s has no API key.
  Sign in to your sub2agent portal and run the install command it shows, or run:
    sub init --server https://<your server> --token sub_k_...
  (SUB2AGENT_SERVER and SUB2AGENT_TOKEN also work.)`, configName(path))
}

// explainDial turns a failed WebSocket dial into a message with a next step.
func explainDial(err error, url string, status int, path string) error {
	return explainDialVia(err, url, status, path, proxyFor(url))
}

// proxyFor is the proxy the dialer used for url (HTTPS_PROXY and friends),
// or "" for a direct connection.
func proxyFor(wsURL string) string {
	u, err := neturl.Parse(wsURL)
	if err != nil {
		return ""
	}
	switch u.Scheme {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	}
	p, err := http.ProxyFromEnvironment(&http.Request{URL: u})
	if err != nil || p == nil {
		return ""
	}
	p.User = nil
	return p.String()
}

func explainDialVia(err error, url string, status int, path, proxy string) error {
	cfgFile := configName(path)
	switch {
	case status == 401 || status == 403:
		return fmt.Errorf(`the server at %s rejected the API key (HTTP %d).
  The key may be mistyped, revoked or expired. Get a new one from your portal, then:
    sub init --token sub_k_...`, url, status)
	case status == 404:
		return fmt.Errorf(`%s has no sub2agent gateway (HTTP 404).
  Check the "server" address in %s; set it with:
    sub init --server https://<your server>`, url, cfgFile)
	case status >= 500:
		return fmt.Errorf(`the server at %s is not answering (HTTP %d): it or the proxy in front of it is down.
  Try again shortly; if it persists, tell whoever runs the server.`, url, status)
	case status != 0:
		return fmt.Errorf("connect %s (HTTP %d): %w", url, status, err)
	}

	var uaErr x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var certErr *x509.CertificateInvalidError
	if errors.As(err, &uaErr) || errors.As(err, &hostErr) || errors.As(err, &certErr) {
		return fmt.Errorf(`cannot trust the server at %s: %v.
  Check the "server" address in %s, or that no proxy is intercepting TLS.`, url, err, cfgFile)
	}

	reason := err.Error()
	var dnsErr *net.DNSError
	var opErr *net.OpError
	switch {
	case errors.As(err, &dnsErr):
		reason = "no such host " + dnsErr.Name
	case strings.Contains(reason, "connection refused"):
		reason = "connection refused"
	case errors.As(err, &opErr) && opErr.Timeout(), strings.Contains(reason, "timeout"), strings.Contains(reason, "deadline exceeded"):
		reason = "timed out"
	}
	via := ""
	if proxy != "" {
		host := url
		if u, perr := neturl.Parse(url); perr == nil {
			host = u.Hostname()
		}
		reason += ", through proxy " + proxy
		via = fmt.Sprintf(`
  The connection went through the proxy from HTTPS_PROXY/ALL_PROXY; to go direct:
    NO_PROXY=%s sub ...`, host)
	}
	return fmt.Errorf(`cannot reach the server at %s (%s).
  Is the address right? It is "server" in %s; change it with:
    sub init --server https://<your server>
  If it is right, the server is down or a network, proxy or firewall is in the way.%s`, url, reason, cfgFile, via)
}

// termModes follows what the remote program switched on, so the exit-time
// reset touches the terminal only after a session drew on it, and leaves the
// alternate screen only when the program entered it (leaving it otherwise
// restores a cursor nobody saved, and the screen jumps).
type termModes struct {
	drew      bool
	altScreen bool
	carry     []byte
}

var altOn = []string{"\x1b[?1049h", "\x1b[?1047h", "\x1b[?47h"}
var altOff = []string{"\x1b[?1049l", "\x1b[?1047l", "\x1b[?47l"}

func lastOf(s string, seqs []string) int {
	at := -1
	for _, q := range seqs {
		if i := strings.LastIndex(s, q); i > at {
			at = i
		}
	}
	return at
}

func (m *termModes) observe(data []byte) {
	if len(data) == 0 {
		return
	}
	m.drew = true
	s := string(m.carry) + string(data)
	on, off := lastOf(s, altOn), lastOf(s, altOff)
	if on > off {
		m.altScreen = true
	} else if off > on {
		m.altScreen = false
	}
	if len(s) > 12 {
		s = s[len(s)-12:]
	}
	m.carry = []byte(s)
}

// reset is what to write on exit; empty when the session never drew.
func (m *termModes) reset() string {
	if !m.drew {
		return ""
	}
	if m.altScreen {
		return terminalReset + "\x1b[?1049l"
	}
	return terminalReset
}
