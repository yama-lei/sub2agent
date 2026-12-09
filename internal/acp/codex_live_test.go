//go:build live

package acp

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"time"
)

// TestCodexBridgeAgainstRealAppServer drives a real `codex app-server`
// through the bridge. Signed out, the prompt must still end, with an error.
func TestCodexBridgeAgainstRealAppServer(t *testing.T) {
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("codex not installed")
	}
	home := t.TempDir()
	cmd := exec.Command("codex", "app-server", "-c", `sandbox_mode="read-only"`)
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()

	client := make(chan *Msg, 64)
	b := &CodexBridge{ShadowDir: t.TempDir(), Version: "1",
		ToAgent:  func(raw []byte) { _, _ = in.Write(append(raw, '\n')) },
		ToClient: func(raw []byte) { m, _ := Parse(raw); client <- m },
	}
	go func() {
		r := bufio.NewReaderSize(out, 1<<16)
		for {
			line, err := ReadLine(r, MaxMessageBytes)
			if len(line) > 0 {
				b.FromAgent(line)
			}
			if err != nil {
				return
			}
		}
	}()
	await := func(id string) *Msg {
		t.Helper()
		deadline := time.After(90 * time.Second)
		for {
			select {
			case m := <-client:
				if m.IsResponse() && string(m.ID) == id {
					return m
				}
			case <-deadline:
				t.Fatalf("no response to %s", id)
			}
		}
	}
	b.FromClient([]byte(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1}}`))
	if m := await("0"); m.Error != nil {
		t.Fatalf("initialize: %v", m.Error.Message)
	}
	b.FromClient([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/","mcpServers":[]}}`))
	m := await("1")
	if m.Error != nil {
		t.Fatalf("session/new: %v", m.Error.Message)
	}
	var sid struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(m.Result, &sid)
	b.FromClient([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"` + sid.SessionID + `","prompt":[{"type":"text","text":"reply PONG"}]}}`))
	m = await("2")
	t.Logf("session %s; prompt result %s error %+v", sid.SessionID, m.Result, m.Error)
}
