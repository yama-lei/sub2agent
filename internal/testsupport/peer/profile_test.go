package peer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// Exercise the same gate used by a rollback client, including when the
// workspace itself contains the client profile.
func TestACPToolGateProtectsCustomConfigAndSiblingState(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	up := websocket.Upgrader{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		if _, _, err := c.ReadMessage(); err != nil {
			return
		}
		if err := c.WriteJSON(proto.Envelope{Type: proto.FrameWelcome}); err != nil {
			return
		}
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	saved := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{TLSClientConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig}
	defer func() { websocket.DefaultDialer = saved }()
	cfg := config.DefaultClient()
	cfg.Server = "wss" + strings.TrimPrefix(srv.URL, "https")
	opts := ACPOptions{Cwd: dir, Agent: "claude", ConfigPath: filepath.Join(dir, "work.toml")}
	tn, _, err := dialTunnel(context.Background(), cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer tn.conn.Close()
	for _, path := range []string{
		"work.toml", "config.toml", "host/host.log", "host/sessions.json",
		"tui/history.jsonl", "tui/ui.json", ".sub2agent-state/other/tui/history.jsonl",
		".sub2agent-state/other/host/sessions.json", "main.go",
	} {
		abs := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(abs), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte("private"), 0600); err != nil {
			t.Fatal(err)
		}
		args, err := json.Marshal(map[string]string{"file_path": abs, "content": "new"})
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"Read", "Write"} {
			got := tn.rt.Execute(context.Background(), proto.MCPCallPayload{CallID: "test", Name: name, Arguments: args})
			if got.IsError != (path != "main.go") {
				t.Errorf("%s %s: %s", name, path, got.Content)
			}
		}
	}
}
