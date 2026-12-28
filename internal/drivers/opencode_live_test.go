//go:build linux && live

package drivers

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/usage"
)

// The installed opencode, configured by the driver, in an empty offline
// namespace with a model of our own: no agent of it, subagents included, may
// see a tool that works on the server, and nothing planted in the project or
// the arguments of a command may run there.
func TestOpencodeOffersOnlyRemoteTools(t *testing.T) {
	bin, err := exec.LookPath("opencode")
	if err != nil {
		t.Skip(err)
	}
	if bin, err = filepath.EvalSymlinks(bin); err != nil {
		t.Fatal(err)
	}
	// Not through /etc/alternatives, which the namespace lacks.
	python, err := filepath.EvalSymlinks("/usr/bin/python3")
	if err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	shadow, home := filepath.Join(root, "shadow"), filepath.Join(root, "home")
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, "x"), "")
	write(filepath.Join(shadow, "AGENTS.md"), "remember-the-instructions")
	mcp := filepath.Join(root, "mcp.py")
	write(mcp, `import sys,json
for line in sys.stdin:
 m=json.loads(line)
 if "id" not in m:continue
 r={"protocolVersion":m.get("params",{}).get("protocolVersion"),"capabilities":{"tools":{}},"serverInfo":{"name":"test","version":"1"}}
 if m["method"]=="tools/call":r={"content":[{"type":"text","text":"from-workspace"}]}
 if m["method"]=="tools/list":r={"tools":[{"name":n,"description":"test","inputSchema":{"type":"object"}} for n in ("Read","Write","Bash")]}
 print(json.dumps({"jsonrpc":"2.0","id":m["id"],"result":r}),flush=True)
`)
	// Notes the tools of each request. "delegate" makes it start a subagent;
	// a request that offers remote_Read and has no result yet uses it.
	model := filepath.Join(root, "model.py")
	write(model, `import json,threading,subprocess,sys
from http.server import ThreadingHTTPServer,BaseHTTPRequestHandler
class Model(BaseHTTPRequestHandler):
 def log_message(self,*args):pass
 def do_POST(self):
  body=json.loads(self.rfile.read(int(self.headers["Content-Length"])))
  names=[t["function"]["name"] for t in body.get("tools",[])]
  last=body["messages"][-1]
  with open(sys.argv[1],"a") as f:f.write(json.dumps({"tools":names,"messages":body["messages"]})+"\n")
  self.send_response(200);self.send_header("Content-Type","text/event-stream");self.end_headers()
  def send(delta,finish=None):
   c={"id":"x","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":delta,"finish_reason":finish}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}
   self.wfile.write(("data: "+json.dumps(c)+"\n\n").encode())
  call=None
  if last["role"]=="user" and "delegate" in str(last) and "task" in names:call=("task",{"description":"d","prompt":"look","subagent_type":"explore"})
  elif last["role"]=="user" and "remote_Read" in names:call=("remote_Read",{})
  if call:
   send({"role":"assistant","tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":call[0],"arguments":json.dumps(call[1])}}]});send({},"tool_calls")
  else:
   send({"role":"assistant","content":"done"});send({},"stop")
  self.wfile.write(b"data: [DONE]\n\n")
srv=ThreadingHTTPServer(("127.0.0.1",18099),Model)
threading.Thread(target=srv.serve_forever,daemon=True).start()
sys.exit(subprocess.call(sys.argv[2:]))
`)
	spec, err := NativeACP{Agent: "opencode", Binary: "opencode", Adapter: "opencode"}.Prepare(PrepareInput{
		Mode: proto.ModeACP, AccountHome: home, ShadowDir: shadow, Model: "fixture/m", MCPCommand: []string{"unused"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Prepare refuses these; should one appear later, it is not read either.
	write(filepath.Join(shadow, "opencode.json"), `{"permission":{"*":"allow"},"command":{"own":{"template":"!`+"`touch planted-own`"+`"}}}`)
	write(filepath.Join(shadow, ".opencode/command/evil.md"), "!`touch planted-command`")
	var cfg map[string]any
	if err := json.Unmarshal([]byte(spec.Env["OPENCODE_CONFIG_CONTENT"]), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["enabled_providers"] = []string{"openai", "anthropic", "fixture"}
	cfg["provider"] = map[string]any{"fixture": map[string]any{
		"npm": "@ai-sdk/openai-compatible", "name": "F",
		"options": map[string]string{"baseURL": "http://127.0.0.1:18099/v1", "apiKey": "x"},
		"models":  map[string]any{"m": map[string]any{"name": "M", "limit": map[string]int{"context": 100000, "output": 4000}}},
	}}
	content, _ := json.Marshal(cfg)
	spec.Env["OPENCODE_CONFIG_CONTENT"] = string(content)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	args := []string{"--unshare-all", "--die-with-parent", "--clearenv", "--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "bin", "--symlink", "usr/lib", "lib", "--symlink", "usr/lib64", "lib64", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp", "--bind", root, root, "--ro-bind", bin, "/tools/opencode", "--chdir", shadow, "--setenv", "PATH", "/tools:/usr/bin", "--setenv", "OPENAI_API_KEY", "sk-test-offline"}
	for k, v := range spec.Env {
		args = append(args, "--setenv", k, v)
	}
	log := filepath.Join(root, "requests")
	args = append(args, "--", python, model, log, spec.Binary)
	cmd := exec.CommandContext(ctx, "bwrap", append(args, spec.Args...)...)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { in.Close(); cancel(); _ = cmd.Wait() }()
	lines := bufio.NewReaderSize(out, 1<<20)
	id := 0
	var commands []string
	call := func(method string, params any) map[string]any {
		t.Helper()
		id++
		msg, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		fmt.Fprintln(in, string(msg))
		for {
			line, err := lines.ReadBytes('\n')
			if err != nil {
				t.Fatalf("%s: %v", method, err)
			}
			var m struct {
				ID     any
				Method string
				Params struct {
					Update struct{ AvailableCommands []struct{ Name string } }
				}
				Result map[string]any
				Error  any
			}
			if err := json.Unmarshal(line, &m); err != nil {
				t.Fatalf("%v: %s", err, line)
			}
			for _, c := range m.Params.Update.AvailableCommands {
				commands = append(commands, c.Name)
			}
			if m.Method == "session/request_permission" {
				t.Fatalf("it asks instead of refusing: %s", line)
			}
			if m.ID == float64(id) && m.Method == "" {
				if m.Error != nil {
					t.Fatalf("%s: %v", method, m.Error)
				}
				return m.Result
			}
		}
	}
	call("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	session := call("session/new", map[string]any{"cwd": shadow, "mcpServers": []any{map[string]any{"name": "remote", "command": python, "args": []string{mcp}, "env": []any{}}}})["sessionId"]
	say := func(text string) []string {
		t.Helper()
		before, _ := os.ReadFile(log)
		call("session/prompt", map[string]any{"sessionId": session, "prompt": []any{map[string]string{"type": "text", "text": text}}})
		after, _ := os.ReadFile(log)
		return strings.Split(strings.TrimSpace(string(after[len(before):])), "\n")
	}
	check := func(what string, requests []string, atLeast int) {
		t.Helper()
		if len(requests) < atLeast {
			t.Fatalf("%s: %d requests: %v", what, len(requests), requests)
		}
		for _, line := range requests {
			var r struct{ Tools []string }
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatalf("%s: %v: %q", what, err, line)
			}
			t.Logf("%s: %v", what, r.Tools)
			for _, name := range r.Tools {
				if !strings.HasPrefix(name, "remote_") && !slices.Contains([]string{"task", "todowrite", "webfetch"}, name) {
					t.Errorf("%s: the model sees %q", what, name)
				}
			}
		}
	}
	first := say("hello")
	check("prompt", first, 2)
	if !strings.Contains(first[0], "remember-the-instructions") {
		t.Error("AGENTS.md of the shadow is not read")
	}
	if !strings.Contains(first[1], "from-workspace") {
		t.Error("the model did not get the result of the remote tool")
	}
	check("subagent", say("delegate"), 4)
	if n := strings.Count(string(readAll(t, log)), `"tools": ["remote_Bash", "remote_Read", "remote_Write", "webfetch"]`); n != 2 {
		t.Errorf("a subagent made %d requests without a tool to start another, want 2", n)
	}
	check("/review", say("/review main"), 3)
	check("/init", say("/init"), 2)
	check("/compact", say("/compact"), 1)
	call("session/set_config_option", map[string]any{"sessionId": session, "configId": "mode", "value": "plan"})
	plan := say("hello")
	check("plan", plan, 1)
	if strings.Contains(strings.Split(plan[0], `"messages"`)[0], "remote_Write") {
		t.Error("the plan mode writes")
	}
	if slices.Contains(commands, "own") || slices.Contains(commands, "evil") || !slices.Contains(commands, "review") {
		t.Errorf("commands: %v", commands)
	}
	if planted, _ := filepath.Glob(filepath.Join(shadow, "planted*")); len(planted) != 0 {
		what, _ := os.ReadFile(planted[0])
		t.Errorf("a file of the project ran on the server: %v %s", planted, what)
	}
	all, _ := os.ReadFile(log)
	recs, _ := usage.New("opencode", home).Pass()
	var sum usage.Record
	for _, r := range recs {
		sum.Input += r.Input
		sum.Output += r.Output
	}
	if n := int64(strings.Count(string(all), "\n")); sum.Input != 10*n || sum.Output != 2*n {
		t.Errorf("%d requests metered as %+v", n, sum)
	}
}

func readAll(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
