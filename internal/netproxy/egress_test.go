package netproxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func connectStatus(t *testing.T, sock, target string) int {
	t.Helper()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = io.WriteString(c, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("CONNECT %s: %v", target, err)
	}
	return resp.StatusCode
}

func getVia(t *testing.T, sock, target string) (int, string) {
	t.Helper()
	tr := &http.Transport{
		Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: "egress"}),
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}
	resp, err := (&http.Client{Transport: tr}).Get(target)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestEgressProxyBlocksPrivateNet pins the sandbox network boundary: the
// CLI's only route out must refuse the host's loopback services, the LAN
// and cloud metadata, by literal address, by name, and by a name that
// resolves to such an address (DNS rebinding).
func TestEgressProxyBlocksPrivateNet(t *testing.T) {
	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "INTERNAL-SERVICE") }))
	defer inner.Close()
	_, port, _ := net.SplitHostPort(inner.Listener.Addr().String())

	sock := filepath.Join(t.TempDir(), "egress.sock")
	e, err := StartEgress(sock, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	e.lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		if host == "rebind.example" {
			return []netip.Addr{netip.MustParseAddr("1.2.3.4"), netip.MustParseAddr("127.0.0.1")}, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}

	for _, target := range []string{
		"127.0.0.1:" + port, "[::1]:" + port, "[::ffff:127.0.0.1]:" + port, "localhost:" + port,
		"rebind.example:" + port, "10.0.0.1:443", "192.168.1.1:80", "172.16.0.1:22",
		"169.254.169.254:80", "100.100.100.200:80", "metadata.google.internal:80",
		"[fd00::1]:443", "[fe80::1]:443", "0.0.0.0:" + port, "[64:ff9b::7f00:1]:" + port,
	} {
		if st := connectStatus(t, sock, target); st != http.StatusForbidden {
			t.Errorf("CONNECT %s: status %d, want 403", target, st)
		}
	}
	if st, body := getVia(t, sock, inner.URL); st != http.StatusForbidden || strings.Contains(body, "INTERNAL-SERVICE") {
		t.Errorf("GET %s via egress: %d %q", inner.URL, st, body)
	}
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "1.1.1.1": true, "2606:4700:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "100.64.0.1": false, "169.254.169.254": false,
		"::1": false, "fc00::1": false, "::ffff:10.0.0.1": false, "2002:7f00:1::": false, "255.255.255.255": false,
	} {
		if got := PublicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("PublicAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

// TestEgressForwardsThroughUpstream checks the allowed path end to end,
// directly and through an HTTP upstream proxy (CONNECT tunnel).
func TestEgressForwardsThroughUpstream(t *testing.T) {
	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "HELLO") }))
	defer inner.Close()
	dir := t.TempDir()

	up, err := StartEgress(filepath.Join(dir, "up.sock"), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	upURL, err := up.ListenTCP()
	if err != nil {
		t.Fatal(err)
	}
	if st, body := getVia(t, filepath.Join(dir, "up.sock"), inner.URL); st != 200 || body != "HELLO" {
		t.Fatalf("direct: %d %q", st, body)
	}

	sock := filepath.Join(dir, "egress.sock")
	e, err := StartEgress(sock, upURL, true)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if st, body := getVia(t, sock, inner.URL); st != 200 || body != "HELLO" {
		t.Fatalf("via upstream: %d %q", st, body)
	}
	if st := connectStatus(t, sock, inner.Listener.Addr().String()); st != 200 {
		t.Fatalf("CONNECT via upstream: %d", st)
	}
}
