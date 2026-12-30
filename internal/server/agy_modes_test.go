package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
	client "github.com/yama-lei/sub2agent/internal/testsupport/peer"
)

// modalAgy is an `agy acp` with permission modes. As in the real one,
// accept-edits and auto cover only the file tools of its own, and what
// happens to a call of an MCP tool is up to the PreToolUse hooks: a prompt
// is the tool call to make, and the reply is what agy would do with it.
const modalAgy = `#!/usr/bin/env python3
import json, os, re, subprocess, sys
G = os.path.join(os.environ["HOME"], ".gemini")
def send(o):
    sys.stdout.write(json.dumps(dict(o, jsonrpc="2.0")) + "\n"); sys.stdout.flush()
NAMES = ["default", "accept-edits", "auto", "plan"]
START = "%s"
modes, n = {}, 0
def decide(call):
    says = "ask"
    for hook in json.load(open(os.path.join(G, "config", "hooks.json"))).values():
        for group in hook.get("PreToolUse", []):
            if re.search(group["matcher"], call["name"]):
                for h in group["hooks"]:
                    out = subprocess.run(["sh", "-c", h["command"]], input=json.dumps({"toolCall": call, "stepIdx": 1}),
                        capture_output=True, text=True).stdout
                    says = json.loads(out)["decision"]
    return says
for line in sys.stdin:
    m = json.loads(line)
    meth, mid, p = m.get("method"), m.get("id"), m.get("params", {})
    if meth == "initialize":
        send({"id": mid, "result": {"protocolVersion": 1, "agentCapabilities": {}}})
    elif meth == "session/new":
        n += 1
        modes["a%%d" %% n] = START
        send({"id": mid, "result": {"sessionId": "a%%d" %% n, "modes": {"currentModeId": START,
            "availableModes": [{"id": i, "name": i} for i in NAMES]}}})
    elif meth == "session/set_mode":
        if p["modeId"] not in NAMES:
            send({"id": mid, "error": {"code": -32602, "message": "no such mode"}})
            continue
        modes[p["sessionId"]] = p["modeId"]
        send({"id": mid, "result": {}})
    elif meth == "session/prompt":
        text = p["prompt"][0]["text"]
        if text.startswith("mode "):
            modes[p["sessionId"]] = text[5:]
            send({"method": "session/update", "params": {"sessionId": p["sessionId"], "update": {"sessionUpdate": "current_mode_update", "currentModeId": text[5:]}}})
        else:
            send({"method": "session/update", "params": {"sessionId": p["sessionId"], "update": {"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": decide(json.loads(text))}}}})
        send({"id": mid, "result": {"stopReason": "end_turn"}})
`

// modalSession talks to a modalAgy through the server.
type modalSession struct {
	t     *testing.T
	in    io.Writer
	lines *bufio.Scanner
	id    int
}

func startModal(t *testing.T, start string) *modalSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	tmp := t.TempDir()
	agy := filepath.Join(tmp, "agy")
	if err := os.WriteFile(agy, []byte(fmt.Sprintf(modalAgy, start)), 0o755); err != nil {
		t.Fatal(err)
	}
	ts := startTestServer(t, map[string]string{"agy": agy}, nil)
	cfg := config.DefaultClient()
	cfg.Server, cfg.Token = ts.URL, ts.Key
	edIn, toAgent := io.Pipe()
	fromAgent, edOut := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = client.RunACP(ctx, cfg, client.ACPOptions{Agent: "agy", Cwd: tmp, In: edIn, Out: edOut, Log: io.Discard})
		edOut.Close()
	}()
	t.Cleanup(func() { toAgent.Close(); <-done })
	s := &modalSession{t: t, in: toAgent, lines: bufio.NewScanner(fromAgent)}
	s.lines.Buffer(nil, 1<<20)
	s.call("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	return s
}

// call returns the text the agent said before it answered, and whether the
// answer is a result.
func (s *modalSession) call(method string, params map[string]any) (said string, ok bool) {
	s.t.Helper()
	s.id++
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": s.id, "method": method, "params": params})
	if _, err := s.in.Write(append(raw, '\n')); err != nil {
		s.t.Fatal(err)
	}
	for s.lines.Scan() {
		var m struct {
			ID     int
			Result json.RawMessage
			Params struct {
				Update struct{ Content struct{ Text string } }
			}
		}
		if err := json.Unmarshal(s.lines.Bytes(), &m); err != nil {
			s.t.Fatal(err)
		}
		said += m.Params.Update.Content.Text
		if m.ID == s.id {
			return said, m.Result != nil
		}
	}
	s.t.Fatalf("the stream ended before the answer to %s", method)
	return "", false
}

func (s *modalSession) open() {
	s.t.Helper()
	if _, ok := s.call("session/new", map[string]any{"cwd": "/", "mcpServers": []any{}}); !ok {
		s.t.Fatal("session/new failed")
	}
}

func (s *modalSession) prompt(id, text string) string {
	s.t.Helper()
	said, _ := s.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": text}}})
	return said
}

func (s *modalSession) mode(id, mode string) bool {
	s.t.Helper()
	_, ok := s.call("session/set_mode", map[string]any{"sessionId": id, "modeId": mode})
	return ok
}

// wants asks what agy does with a tool call on file.
func (s *modalSession) wants(id, tool, file, want string) {
	s.t.Helper()
	call, _ := json.Marshal(map[string]any{"id": "t1", "name": tool, "args": map[string]string{"file_path": file}})
	if got := s.prompt(id, string(call)); got != want {
		s.t.Errorf("%s on %q in %s: %s, want %s", tool, file, id, got, want)
	}
}

// A user pressed Shift+Tab in `sub` with a cloud agy, and nothing changed:
// agy took the mode, but accept-edits and auto cover only its own file
// tools, and in the cloud every edit goes through an MCP tool.
func TestAgyAcceptEditsCoversTheRemoteEditTools(t *testing.T) {
	s := startModal(t, "default")
	s.open()
	s.wants("a1", "mcp_remote_Edit", "main.go", "ask")
	for _, mode := range []string{"accept-edits", "auto"} {
		if !s.mode("a1", mode) {
			t.Fatalf("%s was refused", mode)
		}
		s.wants("a1", "mcp_remote_Edit", "main.go", "allow")
		s.wants("a1", "mcp_remote_Write", "/work/new.go", "allow")
		// These run on the user's machine, outside agy's sandbox.
		s.wants("a1", "mcp_remote_Bash", "main.go", "ask")
		s.wants("a1", "mcp_remote_Write", ".git/hooks/pre-commit", "ask")
		s.wants("a1", "run_command", "main.go", "deny")
	}
	// A mode agy refused is not the mode.
	if s.mode("a1", "nonsense") {
		t.Fatal("nonsense was accepted")
	}
	s.wants("a1", "mcp_remote_Edit", "main.go", "allow")
	// The agent may leave the mode by itself.
	s.prompt("a1", "mode plan")
	s.wants("a1", "mcp_remote_Edit", "main.go", "ask")
	s.prompt("a1", "mode accept-edits")
	s.wants("a1", "mcp_remote_Edit", "main.go", "allow")
	// The hook cannot tell sessions apart, so one that asks decides.
	s.open()
	s.wants("a1", "mcp_remote_Edit", "main.go", "ask")
	s.mode("a2", "auto")
	s.wants("a2", "mcp_remote_Edit", "main.go", "allow")
}

// agy starts some accounts in auto; what the user sees is what holds.
func TestAgyStartingModeCoversTheRemoteEditTools(t *testing.T) {
	s := startModal(t, "auto")
	s.open()
	s.wants("a1", "mcp_remote_Edit", "main.go", "allow")
}
