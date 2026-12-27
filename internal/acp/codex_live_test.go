//go:build live

package acp

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestCodexBridgeAgainstRealAppServer drives a real `codex app-server`
// through the bridge. Signed out, the prompt must still end, with an error.
func TestCodexBridgeAgainstRealAppServer(t *testing.T) {
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("codex not installed")
	}
	cmd := exec.Command("codex", "app-server", "-c", `sandbox_mode="read-only"`)
	cmd.Env = append(os.Environ(), "CODEX_HOME="+t.TempDir())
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

// TestCodexItemsAgainstRealCodex checks with the account of the user's own
// codex that its commands, changes and agents still come in the shapes that
// testdata/codex_items.json has.
func TestCodexItemsAgainstRealCodex(t *testing.T) {
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("codex not installed")
	}
	cmd := exec.Command("codex", "app-server", "-c", `sandbox_mode="workspace-write"`, "-c", `approval_policy="never"`)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	client := make(chan *Msg, 4096)
	b := &CodexBridge{Local: true, Version: "1",
		ToAgent:  func(raw []byte) { _, _ = in.Write(append(raw, '\n')) },
		ToClient: func(raw []byte) { m, _ := Parse(raw); client <- m },
	}
	go func() {
		r := bufio.NewReaderSize(out, 1<<16)
		for {
			line, err := ReadLine(r, MaxMessageBytes)
			if strings.Contains(string(line), `"method":"item/`) && !strings.Contains(string(line), "elta") {
				t.Logf("codex: %.1200s", line)
			}
			if len(line) > 0 {
				b.FromAgent(line)
			}
			if err != nil {
				return
			}
		}
	}()
	session := ""
	var updates []string
	await := func(id string) *Msg {
		t.Helper()
		deadline := time.After(4 * time.Minute)
		for {
			select {
			case m := <-client:
				if m.IsResponse() && string(m.ID) == id {
					return m
				}
				if strings.Contains(string(m.Params), `"tool_call`) || strings.Contains(string(m.Params), aboutTool) {
					t.Logf("acp: %.900s", m.Params)
					updates = append(updates, string(m.Params))
					if !strings.Contains(string(m.Params), session) {
						t.Error("an update in a session that the editor does not know")
					}
				}
			case <-deadline:
				t.Fatalf("no response to %s", id)
			}
		}
	}
	cwd, _ := json.Marshal(t.TempDir())
	b.FromClient([]byte(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1}}`))
	await("0")
	b.FromClient([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":` + string(cwd) + `,"mcpServers":[]}}`))
	m := await("1")
	var sid struct{ SessionID string }
	if m.Error != nil || json.Unmarshal(m.Result, &sid) != nil {
		t.Fatalf("session/new: %+v", m.Error)
	}
	session = sid.SessionID
	const task = "Do exactly this: 1. create pool.txt with the lines a, b, c using apply_patch. 2. change b to B using apply_patch. 3. run the command 'false'. 4. start one subagent that runs 'wc -l pool.txt' and tells the number, wait for it, and tell me the number."
	b.FromClient([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"` + session + `","prompt":[{"type":"text","text":"` + task + `"}]}}`))
	if m = await("2"); m.Error != nil {
		t.Fatalf("prompt: %s", m.Error.Message)
	}
	all := strings.Join(updates, "\n")
	for _, part := range []string{`"type":"diff"`, `"exitCode":1`, `"durationMs":`, `"subagent":true`, `"parent":`} {
		if !strings.Contains(all, part) {
			t.Errorf("nothing has %s", part)
		}
	}
}
