package client

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/gorilla/websocket"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// Live run of the launcher (dev-docs/spec.md §3.6): after a claude session
// ended with /exit and the launcher came back, the first key pressed ("q"
// to quit) did nothing. Run's stdin goroutine was still blocked in Read
// and swallowed it. Once Run returns, the terminal's input must belong to
// whoever reads it next.
func TestSessionEndLeavesNextKeystrokeOnTerminal(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if errors.Is(err, pty.ErrUnsupported) {
		t.Skip("requires a PTY to exercise cooked terminal input")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer ptmx.Close()
	defer tty.Close()
	go io.Copy(io.Discard, ptmx)

	t.Setenv("HOME", t.TempDir())
	up := websocket.Upgrader{}
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		if _, _, err := c.ReadMessage(); err != nil { // hello
			return
		}
		welcome, _ := proto.NewEnvelope(proto.FrameWelcome, 1, 0, "", proto.WelcomePayload{SessionID: "s1", Agent: "claude", Mode: "pty"})
		_ = c.WriteJSON(welcome)
		time.Sleep(300 * time.Millisecond)
		bye, _ := proto.NewEnvelope(proto.FrameClose, 2, 0, "", map[string]int{"exit_code": 0})
		_ = c.WriteJSON(bye)
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer ts.Close()
	saved := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{TLSClientConfig: ts.Client().Transport.(*http.Transport).TLSClientConfig}
	defer func() { websocket.DefaultDialer = saved }()

	cfg := config.DefaultClient()
	cfg.Server = "wss" + strings.TrimPrefix(ts.URL, "https")
	cfg.Token = "sub_k_test"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	code, err := Run(ctx, cfg, RunOptions{Agent: "claude", Cwd: t.TempDir(), In: tty, Out: io.Discard, Notices: io.Discard})
	if err != nil || code != 0 {
		t.Fatalf("Run = %d, %v", code, err)
	}

	// The terminal is back in cooked mode: a line typed now must reach
	// the next reader, here standing in for the launcher.
	if _, err := ptmx.WriteString("q\n"); err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(tty).ReadString('\n')
		got <- line
	}()
	select {
	case line := <-got:
		if strings.TrimSpace(line) != "q" {
			t.Fatalf("next reader got %q, want \"q\"", line)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the keystroke typed after the session ended never reached the terminal's next reader")
	}
}
