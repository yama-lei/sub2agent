package server_test

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bayma888/sub2agent/internal/client"
	"github.com/bayma888/sub2agent/internal/config"
	"github.com/bayma888/sub2agent/internal/controlplane"
	"github.com/bayma888/sub2agent/internal/crypto"
	"github.com/bayma888/sub2agent/internal/server"
	"github.com/bayma888/sub2agent/internal/tools"
)

// TestEndToEndWSSPTYAndReverseMCP builds the real sub2agentd binary, starts a
// real WSS Gateway backed by SQLite ControlPlane, connects via client.Run,
// launches a real remote script inside a real Linux PTY, verifies synced
// CLAUDE.md, invokes the real `_mcp-shim` over stdio to Read a file that exists
// ONLY on the client's local machine, and asserts the content comes back over PTY.
func TestEndToEndWSSPTYAndReverseMCP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	tmp := t.TempDir()

	// 1. Build real sub2agentd binary so _mcp-shim executes as a real child process.
	serverBin := filepath.Join(tmp, "sub2agentd")
	buildCmd := exec.CommandContext(ctx, "go", "build", "-o", serverBin, "../../cmd/sub2agentd")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build sub2agentd: %v\n%s", err, string(out))
	}

	// 2. Create local user workspace (exists ONLY on client side).
	localWS := filepath.Join(tmp, "local-repo")
	_ = os.MkdirAll(localWS, 0o755)
	_ = os.WriteFile(filepath.Join(localWS, "CLAUDE.md"), []byte("SYNC_MARKER_FROM_LOCAL_PROJECT"), 0o644)
	_ = os.WriteFile(filepath.Join(localWS, "secret_code.txt"), []byte("HELLO_FROM_LOCAL_MACHINE_FILE"), 0o644)

	// 3. Create a fake remote CLI script that runs inside the server PTY, checks
	//    synced CLAUDE.md, and calls the real `_mcp-shim` to Read `secret_code.txt`.
	fakeCLI := filepath.Join(tmp, "fake-agent.sh")
	fakeScript := `#!/usr/bin/env python3
import json, os, subprocess, sys

claude_md = open("CLAUDE.md").read()
assert "SYNC_MARKER_FROM_LOCAL_PROJECT" in claude_md, "CLAUDE.md not synced!"

mcp_cmd = json.loads(os.environ["SUB2AGENT_MCP_CMD_JSON"])
# Replace executable with our built sub2agentd binary if needed
mcp_cmd[0] = SERVER_BIN_PATH

p = subprocess.Popen(mcp_cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
def rpc(obj):
    p.stdin.write(json.dumps(obj) + "\n")
    p.stdin.flush()
    return json.loads(p.stdout.readline())

r1 = rpc({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {}})
r2 = rpc({"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
r3 = rpc({"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "Read", "arguments": {"file_path": "secret_code.txt"}}})
p.stdin.close()
p.wait()
print("MCP_RESULT=" + r3["result"]["content"][0]["text"], flush=True)
`
	if err := os.WriteFile(fakeCLI, []byte(strings.Replace(fakeScript, "SERVER_BIN_PATH", strconv.Quote(serverBin), 1)), 0o755); err != nil {
		t.Fatalf("write fakeCLI: %v", err)
	}

	// 4. Start encrypted SQLite ControlPlane + Gateway on loopback.
	box, err := crypto.LoadOrCreateMasterKey("", filepath.Join(tmp, "master.key"))
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	cp, err := controlplane.OpenSQLite(filepath.Join(tmp, "sub2agent.db"), box)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer cp.Close()

	_, rawKey, err := cp.CreateUser(ctx, "e2e-user", []string{"fakeagent"}, 10.0)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_, err = cp.AddAccount(ctx, controlplane.AddAccountParams{
		Agent:          "fakeagent",
		Name:           "fake-acc-1",
		MaxConcurrency: 2,
	})
	if err != nil {
		t.Fatalf("AddAccount: %v", err)
	}

	srvCfg := config.DefaultServer()
	srvCfg.Sandbox.Engine = "none" // dev/test loopback mode
	srvCfg.Binaries["fakeagent"] = fakeCLI
	gw, err := server.NewGateway(srvCfg, cp)
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	defer gw.Close()

	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/session"

	// 5. Run real client over WSS!
	cliCfg := config.DefaultClient()
	cliCfg.Server = wsURL
	cliCfg.Token = rawKey
	cliCfg.Policy.Mode = "local-single"

	var out bytes.Buffer
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer pr.Close()
	defer pw.Close()

	code, err := client.Run(ctx, cliCfg, client.RunOptions{
		Agent: "fakeagent",
		Cwd:   localWS,
		In:    pr,
		Out:   &out,
		Prompter: func(ctx context.Context, req tools.PromptRequest) (tools.ApprovalAction, string) {
			return tools.ApproveOnce, ""
		},
	})
	if err != nil {
		t.Fatalf("client.Run error: %v (output=%q)", err, out.String())
	}
	if code != 0 {
		t.Fatalf("expected exit code 0, got %d (output=%q)", code, out.String())
	}
	if !strings.Contains(out.String(), "HELLO_FROM_LOCAL_MACHINE_FILE") {
		t.Fatalf("expected local file content via Reverse-MCP in PTY output, got:\n%s", out.String())
	}
}
