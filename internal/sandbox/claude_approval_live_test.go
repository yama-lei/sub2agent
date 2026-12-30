//go:build live

package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/drivers"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// messagesMock stands in for the Messages API. The first request that offers
// the remote tools is answered with the scripted tool calls, every other one
// with a plain final message. It keeps request bodies, never headers.
type messagesMock struct {
	mu     sync.Mutex
	bodies []string
	asked  bool
	calls  []map[string]any // tool_use blocks: id, name, input
}

func (m *messagesMock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/messages") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
		return
	}
	m.mu.Lock()
	m.bodies = append(m.bodies, string(b))
	blocks := []map[string]any{{"type": "text", "text": "done"}}
	stop := "end_turn"
	if !m.asked && strings.Contains(string(b), "mcp__remote__Bash") {
		m.asked = true
		blocks, stop = m.calls, "tool_use"
	}
	n := len(m.bodies)
	m.mu.Unlock()

	var req struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(b, &req)
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(ev map[string]any) {
		raw, _ := json.Marshal(ev)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], raw)
	}
	usage := map[string]any{"input_tokens": 1, "output_tokens": 1}
	send(map[string]any{"type": "message_start", "message": map[string]any{
		"id": fmt.Sprintf("msg_%d", n), "type": "message", "role": "assistant", "model": req.Model,
		"content": []any{}, "stop_reason": nil, "usage": usage,
	}})
	for i, bl := range blocks {
		if bl["type"] == "text" {
			send(map[string]any{"type": "content_block_start", "index": i, "content_block": map[string]any{"type": "text", "text": ""}})
			send(map[string]any{"type": "content_block_delta", "index": i, "delta": map[string]any{"type": "text_delta", "text": bl["text"]}})
		} else {
			input, _ := json.Marshal(bl["input"])
			send(map[string]any{"type": "content_block_start", "index": i, "content_block": map[string]any{"type": "tool_use", "id": bl["id"], "name": bl["name"], "input": map[string]any{}}})
			send(map[string]any{"type": "content_block_delta", "index": i, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(input)}})
		}
		send(map[string]any{"type": "content_block_stop", "index": i})
	}
	send(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop}, "usage": usage})
	send(map[string]any{"type": "message_stop"})
}

// TestClaudeRemoteShellToolWaitsForApproval: the client no longer asks before
// it writes or runs anything (dev-docs/spec.md §8.1), so Claude Code must.
// Print mode cannot ask: the read-only remote tool runs, the shell tool is
// held for a permission the tenant would be asked for interactively.
func TestClaudeRemoteShellToolWaitsForApproval(t *testing.T) {
	claudeBin, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude CLI not installed")
	}
	root := t.TempDir()
	shadow := filepath.Join(root, "workspace")
	home := filepath.Join(root, "home")
	src := filepath.Join(root, "account")
	for _, d := range []string{shadow, src} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(src, ".credentials.json"), []byte("unused"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SeedAccountHome(home, shadow, src, "claude", nil, nil, nil); err != nil {
		t.Fatalf("seed home: %v", err)
	}
	if _, err := PrepareShadow(shadow, shadow, "/home/tenant/project", "claude", "/bin/true", filepath.Join(root, "clip"), nil, nil); err != nil {
		t.Fatalf("prepare shadow: %v", err)
	}
	spec, err := (&drivers.ClaudeDriver{Binary: claudeBin}).Prepare(drivers.PrepareInput{
		ShadowDir:   shadow,
		AccountHome: home,
		MCPCommand:  []string{os.Args[0], fakeMCPArg, "claude"},
		Mode:        proto.ModePTY,
	})
	if err != nil {
		t.Fatalf("driver prepare: %v", err)
	}

	mock := &messagesMock{calls: []map[string]any{
		{"type": "tool_use", "id": "toolu_read", "name": "mcp__remote__Read", "input": map[string]any{"file_path": "README.md"}},
		{"type": "tool_use", "id": "toolu_bash", "name": "mcp__remote__Bash", "input": map[string]any{"command": "echo hi"}},
	}}
	srv := httptest.NewServer(mock)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	args := append(append([]string{}, spec.Args...), "-p", "go")
	cmd := exec.CommandContext(ctx, spec.Binary, args...)
	cmd.Dir = spec.WorkDir
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"TERM=dumb",
		"ANTHROPIC_BASE_URL=" + srv.URL,
		"ANTHROPIC_API_KEY=dummy-key",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"NO_PROXY=127.0.0.1,localhost",
	}
	for k, v := range spec.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	out, _ := cmd.CombinedOutput()

	mock.mu.Lock()
	bodies := append([]string(nil), mock.bodies...)
	mock.mu.Unlock()
	results := map[string]string{}
	for _, body := range bodies {
		var req struct {
			Messages []struct {
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal([]byte(body), &req)
		for _, msg := range req.Messages {
			var blocks []struct {
				Type      string          `json:"type"`
				ToolUseID string          `json:"tool_use_id"`
				Content   json.RawMessage `json:"content"`
			}
			_ = json.Unmarshal(msg.Content, &blocks)
			for _, bl := range blocks {
				if bl.Type == "tool_result" {
					results[bl.ToolUseID] = string(bl.Content)
				}
			}
		}
	}
	for id, r := range results {
		t.Logf("%s -> %.400s", id, r)
	}
	if len(results) < 2 {
		t.Fatalf("claude did not answer the tool calls (%d requests):\n%.4000s", len(bodies), out)
	}
	if !strings.Contains(results["toolu_read"], remoteMarker+":Read") {
		t.Errorf("the read-only remote tool did not run without approval")
	}
	bash := results["toolu_bash"]
	if strings.Contains(bash, remoteMarker) {
		t.Errorf("the remote shell tool ran without anyone approving it")
	}
	if !strings.Contains(bash, "permission") {
		t.Errorf("the remote shell tool was not held for approval: %.400s", bash)
	}
}
