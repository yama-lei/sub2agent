package client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/yama-lei/sub2agent/internal/config"
)

// runBeforeSession captures the client's output, using a real TTY on platforms
// where the PTY library supports opening one.
func runBeforeSession(t *testing.T, cfg config.ClientConfig) (string, int, error) {
	t.Helper()
	ptmx, tty, err := pty.Open()
	var input io.Reader = strings.NewReader("")
	switch {
	case err == nil:
		defer ptmx.Close()
		defer tty.Close()
		go io.Copy(io.Discard, ptmx)
		input = tty
	case errors.Is(err, pty.ErrUnsupported):
		// The setup and dial diagnostics also apply to redirected input.
	default:
		t.Fatal(err)
	}
	out := &strings.Builder{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	code, err := Run(ctx, cfg, RunOptions{
		Agent: "claude", Cwd: t.TempDir(), In: input, Out: out, Notices: io.Discard,
		ConfigPath: "/home/u/.config/sub2agent/config.toml",
	})
	return out.String(), code, err
}

// A fresh machine ran `sub` with an empty config: it dialled a built-in
// ws://127.0.0.1:8443, printed a screenful of blank lines and
// "connect: connection refused", and said nothing about how to set it up.
func TestEmptyConfigExplainsSetupInsteadOfDialing(t *testing.T) {
	out, code, err := runBeforeSession(t, config.DefaultClient())
	if err == nil || code == 0 {
		t.Fatalf("Run with no server or key succeeded (code %d)", code)
	}
	msg := err.Error()
	for _, want := range []string{"not set up", "/home/u/.config/sub2agent/config.toml", "sub init --server", "--token"} {
		if !strings.Contains(msg, want) {
			t.Errorf("setup hint lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "127.0.0.1") {
		t.Errorf("hint mentions the built-in loopback address:\n%s", msg)
	}
	if out != "" {
		t.Errorf("terminal was written to before any session: %q", out)
	}
}

// The failed connect above also wrote the exit-time terminal reset, whose
// "leave alternate screen" moved the cursor and left the screen blank.
func TestFailedConnectLeavesTerminalAlone(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	cfg := config.DefaultClient()
	cfg.Server = "ws://" + addr
	cfg.Token = "sub_k_test"
	out, _, err := runBeforeSession(t, cfg)
	if err == nil {
		t.Fatal("Run against a closed port succeeded")
	}
	if out != "" {
		t.Errorf("terminal was written to though no session started: %q", out)
	}
	msg := err.Error()
	for _, want := range []string{"cannot reach", addr, "sub init --server"} {
		if !strings.Contains(msg, want) {
			t.Errorf("connect error lacks %q:\n%s", want, msg)
		}
	}
}

// A revoked or mistyped key surfaced as "websocket: bad handshake (HTTP 401)".
func TestRejectedKeyExplainsHowToFix(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()
	cfg := config.DefaultClient()
	cfg.Server = srv.URL
	cfg.Token = "sub_k_revoked"
	out, _, err := runBeforeSession(t, cfg)
	if err == nil {
		t.Fatal("Run with a rejected key succeeded")
	}
	if out != "" {
		t.Errorf("terminal was written to though no session started: %q", out)
	}
	msg := err.Error()
	for _, want := range []string{"API key", "sub init --token"} {
		if !strings.Contains(msg, want) {
			t.Errorf("401 error lacks %q:\n%s", want, msg)
		}
	}
}

// Behind HTTPS_PROXY an unknown host came back as "(EOF)": the proxy hid
// the cause, and the message did not say a proxy was involved.
func TestDialErrorNamesTheProxy(t *testing.T) {
	err := explainDialVia(io.EOF, "wss://nope.invalid/v1/session", 0, "/c.toml", "http://127.0.0.1:7897")
	msg := err.Error()
	for _, want := range []string{"through proxy http://127.0.0.1:7897", "NO_PROXY=nope.invalid"} {
		if !strings.Contains(msg, want) {
			t.Errorf("proxied dial error lacks %q:\n%s", want, msg)
		}
	}
}
