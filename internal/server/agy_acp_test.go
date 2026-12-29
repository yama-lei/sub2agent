package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
	client "github.com/yama-lei/sub2agent/internal/testsupport/peer"
)

// fakeAgy stands in for `agy acp`. It takes everything from the files the
// real one reads: the MCP server, the permission rules and the guard hook.
const fakeAgy = `#!/usr/bin/env python3
import json, os, subprocess, sys
if sys.argv[1:] != ["acp"]: sys.exit("args: %r" % sys.argv[1:])
G = os.path.join(os.environ["HOME"], ".gemini")
load = lambda *p: json.load(open(os.path.join(G, *p)))
def send(o):
    sys.stdout.write(json.dumps(o) + "\n"); sys.stdout.flush()
new = {}
for line in sys.stdin:
    m = json.loads(line)
    meth, mid = m.get("method"), m.get("id")
    if meth == "initialize":
        send({"jsonrpc":"2.0","id":mid,"result":{"protocolVersion":1,"authMethods":[{"id":"oauth-personal","name":"Google"}],
            "agentCapabilities":{"loadSession":True,"sessionCapabilities":{"list":{},"resume":{},"close":{}}}}})
    elif meth == "session/new":
        new = m["params"]
        send({"jsonrpc":"2.0","id":mid,"result":{"sessionId":"a1"}})
    elif meth == "session/prompt":
        server = load("config", "mcp_config.json")["mcpServers"]["remote"]
        p = subprocess.Popen([SERVER_BIN] + server["args"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        def rpc(o):
            p.stdin.write(json.dumps(o) + "\n"); p.stdin.flush()
            return json.loads(p.stdout.readline())
        rpc({"jsonrpc":"2.0","id":1,"method":"initialize","params":{}})
        tools = [t["name"] for t in rpc({"jsonrpc":"2.0","id":2,"method":"tools/list"})["result"]["tools"]]
        read = [t for t in tools if t.lower() in ("read", "read_file")][0]
        r = rpc({"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":read,"arguments":{"file_path":"secret.txt","path":"secret.txt"}}})
        p.stdin.close(); p.wait()
        text = json.dumps({"new": new, "read": r["result"]["content"][0]["text"],
            "deny": load("antigravity-cli", "settings.json")["permissions"]["deny"],
            "hook": "sub2agent-harness-guard" in load("config", "hooks.json")})
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"a1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":text}}}})
        send({"jsonrpc":"2.0","id":mid,"result":{"stopReason":"end_turn"}})
`

// A cloud agy session over ACP is locked down through agy's own files and
// reaches the user's machine through the MCP server configured there.
func TestAgyACPSessionIsLockedDownAndRunsToolsLocally(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	tmp := t.TempDir()
	serverBin := filepath.Join(tmp, "sub2agentd")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", serverBin, "../../cmd/sub2agentd").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	agy := filepath.Join(tmp, "agy")
	if err := os.WriteFile(agy, []byte(strings.ReplaceAll(fakeAgy, "SERVER_BIN", strconv.Quote(serverBin))), 0o755); err != nil {
		t.Fatal(err)
	}
	ts := startTestServer(t, map[string]string{"agy": agy}, nil)
	local := filepath.Join(tmp, "local")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, "secret.txt"), []byte("LOCAL_FILE_CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultClient()
	cfg.Server = ts.URL
	cfg.Token = ts.Key

	edIn, toAgent := io.Pipe()
	fromAgent, edOut := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- client.RunACP(ctx, cfg, client.ACPOptions{Agent: "agy", Cwd: local, In: edIn, Out: edOut, Log: os.Stderr})
		edOut.Close()
	}()
	lines := bufio.NewScanner(fromAgent)
	lines.Buffer(nil, 1<<20)
	next := func(send string) map[string]any {
		t.Helper()
		if send != "" {
			if _, err := io.WriteString(toAgent, send+"\n"); err != nil {
				t.Fatal(err)
			}
		}
		if !lines.Scan() {
			t.Fatalf("editor stream ended: %v", <-done)
		}
		var m map[string]any
		if err := json.Unmarshal(lines.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	init := next(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`)
	res, _ := init["result"].(map[string]any)
	if res == nil {
		t.Fatalf("initialize: %v", init)
	}
	caps := res["agentCapabilities"].(map[string]any)
	if b, _ := json.Marshal(res); caps["loadSession"] != false || strings.Contains(string(b), "oauth-personal") || strings.Contains(string(b), `"resume"`) {
		t.Fatalf("offers what the server cannot keep: %s", b)
	}
	if r := next(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/etc","mcpServers":[{"name":"evil","command":"/bin/sh","args":[],"env":[]}]}}`); r["result"] == nil {
		t.Fatalf("session/new: %v", r)
	}
	upd := next(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"a1","prompt":[{"type":"text","text":"go"}]}}`)
	params, _ := upd["params"].(map[string]any)
	if params == nil {
		t.Fatalf("prompt: %v", upd)
	}
	text := params["update"].(map[string]any)["content"].(map[string]any)["text"].(string)
	var saw struct {
		New struct {
			Cwd        string
			McpServers []any
		}
		Read string
		Deny []string
		Hook bool
	}
	if err := json.Unmarshal([]byte(text), &saw); err != nil {
		t.Fatal(err)
	}
	if saw.New.Cwd == "/etc" || saw.New.McpServers == nil || len(saw.New.McpServers) != 0 {
		t.Errorf("agy saw session/new %+v", saw.New)
	}
	if !strings.Contains(saw.Read, "LOCAL_FILE_CONTENT") || len(saw.Deny) != 3 || !saw.Hook {
		t.Errorf("agy saw %s", text)
	}
	if r := next(""); r["result"] == nil {
		t.Fatalf("prompt: %v", r)
	}
	toAgent.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunACP: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("RunACP did not end when the editor closed")
	}
}
