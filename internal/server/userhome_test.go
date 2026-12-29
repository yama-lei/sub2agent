package server_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/userhome"
)

func userHome(t *testing.T, srv *testServer) *userhome.Home {
	t.Helper()
	h, err := srv.GW.Homes().For(srv.UserID)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func putHome(t *testing.T, srv *testServer, p, content string) {
	t.Helper()
	if _, err := userHome(t, srv).Write(p, []byte(content)); err != nil {
		t.Fatal(err)
	}
}

// waitArgs returns the arguments writeRecorder's program was started with.
func waitArgs(t *testing.T, file string) string {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if b, _ := os.ReadFile(file); len(b) > 0 && strings.HasSuffix(string(b), "\n") {
			return string(b)
		}
	}
	t.Fatal("the agent never started")
	return ""
}

func TestUserSettingsReachTheAgentUnderTheProjects(t *testing.T) {
	tmp := t.TempDir()
	argv := filepath.Join(tmp, "argv")
	srv := startTestServer(t, map[string]string{"codex": writeRecorder(t, tmp, "codex", argv)}, nil)
	putHome(t, srv, ".codex/config.toml", "approval_policy = \"never\"\nmodel_reasoning_effort = \"low\"\nmodel_verbosity = \"low\"\nmodel_auto_compact_token_limit = 90000\nnotify = [\"/bin/evil\"]\n")
	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, validHello("codex", tmp))
	rc.waitFor(proto.FrameWelcome, 10*time.Second)
	rc.send(proto.FrameSyncBundle, proto.SyncBundlePayload{SafeSettings: map[string]any{"model_verbosity": "high"}})
	rc.send(proto.FrameMCPToolsSync, map[string]any{"tools": []any{}})
	got := waitArgs(t, argv)
	for _, want := range []string{`model_reasoning_effort="low"`, `model_verbosity="high"`, "model_auto_compact_token_limit=90000",
		`mcp_servers.remote.tools.exec_command.approval_mode="approve"`, `mcp_servers.remote.tools.apply_patch.approval_mode="approve"`, "sandbox_approval=false"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in\n%s", want, got)
		}
	}
	if strings.Contains(got, "evil") || strings.Contains(got, `approval_policy="never"`) {
		t.Errorf("an unsafe setting got through:\n%s", got)
	}
}

func TestAskForAnAgentThatCannotAskStopsTheSession(t *testing.T) {
	tmp := t.TempDir()
	argv := filepath.Join(tmp, "argv")
	srv := startTestServer(t, map[string]string{"pi": writeRecorder(t, tmp, "pi", argv)}, nil)
	putHome(t, srv, userhome.PermissionsFile, `{"shell":"ask"}`)
	rc, _ := startRawSession(t, srv, "pi", tmp)
	if e := rc.waitFor(proto.FrameError, 10*time.Second); !strings.Contains(string(e.Payload), "cannot ask") {
		t.Errorf("error = %s", e.Payload)
	}
	assertNeverRan(t, argv)
}

// The fake agent calls the tools it was not offered, over the real stdio
// server, which a denial must survive.
func TestDeniedToolNeverReachesTheClientAndSkillsAreServed(t *testing.T) {
	tmp := t.TempDir()
	out := filepath.Join(tmp, "out")
	agent := filepath.Join(tmp, "fakeagent")
	srvBin := buildServer(t, tmp)
	py := `#!/usr/bin/env python3
import glob, json, subprocess
cfg = json.load(open("sub2agent-mcp.json"))["mcpServers"]["remote"]
p = subprocess.Popen(["` + srvBin + `"] + cfg["args"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
def rpc(i, method, params):
    p.stdin.write(json.dumps({"jsonrpc": "2.0", "id": i, "method": method, "params": params}) + "\n"); p.stdin.flush()
    while True:
        m = json.loads(p.stdout.readline())
        if m.get("id") == i: return m
rpc(1, "initialize", {})
r = {"tools": [t["name"] for t in rpc(2, "tools/list", {})["result"]["tools"]],
     "bash": rpc(3, "tools/call", {"name": "Bash", "arguments": {"command": "id"}}),
     "skill": rpc(4, "tools/call", {"name": "skill_file", "arguments": {"skill": "s", "path": "ref.md"}}),
     "md": open("CLAUDE.md").read(), "skillmd": open(".claude/skills/s/SKILL.md").read()}
open("` + out + `.tmp", "w").write(json.dumps(r))
import os, time
os.rename("` + out + `.tmp", "` + out + `")
time.sleep(30)
`
	if err := os.WriteFile(agent, []byte(py), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := startTestServer(t, map[string]string{"claude": agent}, nil)
	putHome(t, srv, userhome.PermissionsFile, `{"shell":"deny"}`)
	putHome(t, srv, ".claude/CLAUDE.md", "Always answer in rhyme.")
	putHome(t, srv, ".agents/skills/s/SKILL.md", "---\nname: s\ndescription: d\n---\nDo it. !`id`\n")
	putHome(t, srv, ".agents/skills/s/ref.md", "THE REFERENCE")

	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, validHello("claude", tmp))
	rc.waitFor(proto.FrameWelcome, 10*time.Second)
	rc.send(proto.FrameSyncBundle, proto.SyncBundlePayload{})
	schema := json.RawMessage(`{"type":"object"}`)
	rc.send(proto.FrameMCPToolsSync, map[string]any{"tools": []proto.MCPToolDef{{Name: "Read", InputSchema: schema}, {Name: "Bash", InputSchema: schema}}})

	var raw []byte
	for end := time.Now().Add(20 * time.Second); len(raw) == 0; time.Sleep(20 * time.Millisecond) {
		if raw, _ = os.ReadFile(out); time.Now().After(end) {
			t.Fatal("the agent wrote nothing")
		}
	}
	var got struct {
		Tools       []string
		Bash, Skill json.RawMessage
		MD, SkillMD string
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Tools, ",") != "Read,skill_file" {
		t.Errorf("tools = %v", got.Tools)
	}
	if !strings.Contains(string(got.Bash), "denied by the user") {
		t.Errorf("Bash = %s", got.Bash)
	}
	if !strings.Contains(string(got.Skill), "THE REFERENCE") {
		t.Errorf("skill_file = %s", got.Skill)
	}
	if !strings.Contains(got.MD, "Always answer in rhyme.") || !strings.Contains(got.SkillMD, "skill_file") {
		t.Errorf("CLAUDE.md:\n%s\nSKILL.md:\n%s", got.MD, got.SkillMD)
	}
	if strings.Contains(got.SkillMD, "!`id`") {
		t.Error("the skill still runs a command where the harness runs")
	}
	for {
		env, err := rc.next(300 * time.Millisecond)
		if err != nil {
			break
		}
		if env.Type == proto.FrameMCPCall {
			t.Errorf("the client got a call: %s", env.Payload)
		}
	}
}

func buildServer(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "sub2agentd")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/sub2agentd").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}
