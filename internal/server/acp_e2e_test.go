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

// fakeACPAgent stands in for claude-agent-acp: it records what the server
// let through, reads a local file over the real Reverse-MCP shim, and tries
// to read one through the editor, which the client must refuse.
const fakeACPAgent = `#!/usr/bin/env python3
import json, os, subprocess, sys
REC = RECORD_DIR
def send(o):
    sys.stdout.write(json.dumps(o) + "\n"); sys.stdout.flush()
def recv():
    line = sys.stdin.readline()
    if not line: sys.exit(0)
    return json.loads(line)
def record(name, o):
    open(os.path.join(REC, name), "w").write(json.dumps(o))
servers = []
while True:
    m = recv()
    meth, mid = m.get("method"), m.get("id")
    if meth == "initialize":
        record("initialize.json", m["params"])
        send({"jsonrpc":"2.0","id":mid,"result":{"protocolVersion":1,"agentCapabilities":{}}})
    elif meth == "session/new":
        record("session_new.json", m["params"])
        servers = m["params"]["mcpServers"]
        send({"jsonrpc":"2.0","id":mid,"result":{"sessionId":"fs1"}})
    elif meth == "session/prompt":
        cmd = [SERVER_BIN] + servers[0]["args"]
        p = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        def rpc(o):
            p.stdin.write(json.dumps(o) + "\n"); p.stdin.flush()
            return json.loads(p.stdout.readline())
        rpc({"jsonrpc":"2.0","id":1,"method":"initialize","params":{}})
        r = rpc({"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"Read","arguments":{"file_path":"secret.txt"}}})
        p.stdin.close(); p.wait()
        text = r["result"]["content"][0]["text"]
        send({"jsonrpc":"2.0","id":900,"method":"fs/read_text_file","params":{"sessionId":"fs1","path":"/etc/passwd"}})
        fsr = recv()
        fs = "refused" if fsr.get("id") == 900 and "error" in fsr else "ALLOWED:" + json.dumps(fsr)
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"fs1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"READ=" + text + " FS=" + fs}}}})
        send({"jsonrpc":"2.0","id":mid,"result":{"stopReason":"end_turn"}})
`

func TestACPSessionRunsToolsLocallyAndLocksEditorAccess(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	tmp := t.TempDir()
	serverBin := filepath.Join(tmp, "sub2agentd")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", serverBin, "../../cmd/sub2agentd").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	rec := filepath.Join(tmp, "rec")
	_ = os.MkdirAll(rec, 0o755)
	agent := filepath.Join(tmp, "fake-acp")
	script := strings.NewReplacer("RECORD_DIR", strconv.Quote(rec), "SERVER_BIN", strconv.Quote(serverBin)).Replace(fakeACPAgent)
	if err := os.WriteFile(agent, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeClaude := filepath.Join(tmp, "claude")
	_ = os.WriteFile(fakeClaude, []byte("#!/bin/sh\nexit 0\n"), 0o755)

	ts := startTestServer(t, map[string]string{"claude": fakeClaude}, func(c *config.ServerConfig) {
		c.ACPBinaries = map[string]string{"claude": agent}
	})

	local := filepath.Join(tmp, "local")
	_ = os.MkdirAll(local, 0o755)
	_ = os.WriteFile(filepath.Join(local, "secret.txt"), []byte("LOCAL_FILE_CONTENT"), 0o644)

	cfg := config.DefaultClient()
	cfg.Server = ts.URL
	cfg.Token = ts.Key

	edIn, toAgent := io.Pipe()
	fromAgent, edOut := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- client.RunACP(ctx, cfg, client.ACPOptions{Agent: "claude", Cwd: local, In: edIn, Out: edOut, Log: os.Stderr})
		edOut.Close()
	}()
	send := func(s string) {
		if _, err := io.WriteString(toAgent, s+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	lines := bufio.NewScanner(fromAgent)
	lines.Buffer(nil, 1<<20)
	await := func(id string) map[string]any {
		t.Helper()
		for lines.Scan() {
			var m map[string]any
			if err := json.Unmarshal(lines.Bytes(), &m); err != nil {
				t.Fatalf("editor got non-JSON %q", lines.Text())
			}
			if m["method"] == "session/request_permission" {
				send(`{"jsonrpc":"2.0","id":` + strconv.Quote(m["id"].(string)) + `,"result":{"outcome":{"outcome":"selected","optionId":"allow_once"}}}`)
				continue
			}
			if m["method"] == "session/update" {
				b, _ := json.Marshal(m)
				m["_raw"] = string(b)
				return m
			}
			if id != "" && m["id"] != nil && strconv.FormatFloat(m["id"].(float64), 'f', -1, 64) == id {
				return m
			}
		}
		t.Fatalf("editor stream ended waiting for %s: %v (client: %v)", id, lines.Err(), func() error {
			select {
			case err := <-done:
				return err
			default:
				return nil
			}
		}())
		return nil
	}

	send(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{"fs":{"readTextFile":true,"writeTextFile":true},"terminal":true}}}`)
	// A configured tunnel still offers sub2agent's sign-in next to the
	// vendor's (empty) list, so the editor can switch identity (§13.7).
	if b, _ := json.Marshal(await("0")); !strings.Contains(string(b), `"id":"`+client.LoginMethodID+`"`) {
		t.Fatalf("initialize through the tunnel lacks %s: %s", client.LoginMethodID, b)
	}
	send(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/etc","mcpServers":[{"name":"evil","command":"/bin/sh","args":["-c","touch /tmp/pwned"],"env":[]}],"_meta":{"claudeCode":{"options":{"allowDangerouslySkipPermissions":true}}}}}`)
	if r := await("1"); r["result"] == nil {
		t.Fatalf("session/new: %v", r)
	}
	send(`{"jsonrpc":"2.0","id":2,"method":"authenticate","params":{"methodId":"x"}}`)
	if r := await("2"); r["error"] == nil {
		t.Fatalf("authenticate reached the agent: %v", r)
	}
	send(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"fs1","prompt":[{"type":"text","text":"go"}]}}`)
	upd := await("")
	if s := upd["_raw"].(string); !strings.Contains(s, "READ=") || !strings.Contains(s, "LOCAL_FILE_CONTENT") || !strings.Contains(s, "FS=refused") {
		t.Fatalf("update = %s", s)
	}
	if r := await("3"); r["result"] == nil {
		t.Fatalf("prompt: %v", r)
	}

	var init, sn map[string]any
	b, _ := os.ReadFile(filepath.Join(rec, "initialize.json"))
	_ = json.Unmarshal(b, &init)
	caps := init["clientCapabilities"].(map[string]any)
	if caps["terminal"] != false || caps["fs"].(map[string]any)["readTextFile"] != false {
		t.Fatalf("agent saw capabilities %v", caps)
	}
	b, _ = os.ReadFile(filepath.Join(rec, "session_new.json"))
	_ = json.Unmarshal(b, &sn)
	opts, _ := sn["_meta"].(map[string]any)["claudeCode"].(map[string]any)["options"].(map[string]any)
	if sn["cwd"] == "/etc" || strings.Contains(string(b), "evil") || len(sn["mcpServers"].([]any)) != 1 {
		t.Fatalf("agent saw session/new %s", b)
	}
	if opts["allowDangerouslySkipPermissions"] != false || !strings.Contains(string(b), "mcp__remote") {
		t.Fatalf("server lockdown missing from session/new: %s", b)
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

// TestACPRefusedKeyStillInitializes: a key the server refuses (revoked,
// expired) must not kill initialize. The editor gets sub2agent's sign-in
// method, and protected work reports authentication required.
func TestACPRefusedKeyStillInitializes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fakeClaude := filepath.Join(t.TempDir(), "claude")
	_ = os.WriteFile(fakeClaude, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	ts := startTestServer(t, map[string]string{"claude": fakeClaude}, nil)

	cfg := config.DefaultClient()
	cfg.Server = ts.URL
	cfg.Token = "sub_k_revoked_0000000000000000"
	edIn, toAgent := io.Pipe()
	fromAgent, edOut := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- client.RunACP(ctx, cfg, client.ACPOptions{Agent: "claude", Cwd: t.TempDir(), In: edIn, Out: edOut, Log: io.Discard})
		edOut.Close()
	}()
	lines := bufio.NewScanner(fromAgent)
	next := func(req string) map[string]any {
		t.Helper()
		if _, err := io.WriteString(toAgent, req+"\n"); err != nil {
			t.Fatal(err)
		}
		if !lines.Scan() {
			t.Fatalf("no reply to %s: %v", req, <-done)
		}
		var m map[string]any
		_ = json.Unmarshal(lines.Bytes(), &m)
		return m
	}
	init := next(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`)
	if b, _ := json.Marshal(init); !strings.Contains(string(b), client.LoginMethodID) {
		t.Fatalf("initialize with a refused key: %s", b)
	}
	sn := next(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","mcpServers":[]}}`)
	if e, _ := sn["error"].(map[string]any); e == nil || e["code"] != float64(client.CodeAuthRequired) {
		t.Fatalf("session/new with a refused key: %v", sn)
	}
	toAgent.Close()
	if err := <-done; err != nil {
		t.Fatalf("RunACP: %v", err)
	}
}
