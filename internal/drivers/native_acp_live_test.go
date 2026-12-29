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
	"strings"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// Exercise the installed adapters in an empty, offline namespace. No vendor
// credentials are used. The MCP marker is written only on tools/list.
func TestNativeACPDiscovery(t *testing.T) {
	for _, agent := range []string{"pi", "omp"} {
		t.Run(agent, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, "home")
			if err := os.Mkdir(home, 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			args := []string{"--unshare-all", "--die-with-parent", "--clearenv", "--ro-bind", "/usr", "/usr", "--ro-bind-try", "/etc/alternatives", "/etc/alternatives", "--symlink", "usr/bin", "bin", "--symlink", "usr/lib", "lib", "--symlink", "usr/lib64", "lib64", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp", "--bind", root, root, "--chdir", root, "--setenv", "PATH", "/tools:/usr/bin", "--setenv", "OPENAI_API_KEY", "sk-test-offline", "--setenv", "PI_OFFLINE", "1"}
			adapter := "omp"
			if agent == "pi" {
				adapter = "pi-acp"
			}
			programs := []string{adapter}
			if agent == "pi" {
				programs = append(programs, "node", "pi")
			}
			for _, bin := range programs {
				src, err := exec.LookPath(bin)
				if err != nil {
					t.Skip(err)
				}
				src, err = filepath.EvalSymlinks(src)
				if err != nil {
					t.Fatal(err)
				}
				dst := "/tools/" + bin
				if parent, rel, ok := strings.Cut(src, "/node_modules/"); ok {
					dir := "/packages/" + bin + "/node_modules"
					args = append(args, "--ro-bind", parent+"/node_modules", dir, "--symlink", dir+"/"+rel, dst)
				} else {
					args = append(args, "--ro-bind", src, dst)
				}
			}
			mock := filepath.Join(root, "mock.py")
			if err := os.WriteFile(mock, []byte(`import sys,json
for line in sys.stdin:
 m=json.loads(line)
 if "id" not in m:continue
 r={"protocolVersion":m.get("params",{}).get("protocolVersion"),"capabilities":{"tools":{}},"serverInfo":{"name":"test","version":"1"}}
 if m["method"]=="tools/call":
  assert m["params"]["name"]=="read"
  r={"content":[{"type":"text","text":"from-workspace"}]}
 if m["method"]=="tools/list":
  open(sys.argv[1],"w").close()
  r={"tools":[{"name":"read","description":"test","inputSchema":{"type":"object"}}]}
 print(json.dumps({"jsonrpc":"2.0","id":m["id"],"result":r}),flush=True)
`), 0600); err != nil {
				t.Fatal(err)
			}
			// The memory file lists the synced skills; both must reach the model.
			skill := filepath.Join(root, ".agents", "skills", "probe")
			if err := os.MkdirAll(skill, 0700); err != nil {
				t.Fatal(err)
			}
			for path, text := range map[string]string{
				filepath.Join(skill, "SKILL.md"): "---\nname: probe\ndescription: test\n---\nSKILL-BODY\n",
				filepath.Join(root, "AGENTS.md"): "CONTEXT-MARKER\n",
			} {
				if err := os.WriteFile(path, []byte(text), 0600); err != nil {
					t.Fatal(err)
				}
			}
			marker := filepath.Join(root, "discovered")
			commands := []string{"/usr/bin/python3", mock, marker}
			driver := NativeACP{Agent: agent, Binary: "pi", Adapter: adapter}
			spec, err := driver.Prepare(PrepareInput{Mode: proto.ModeACP, AccountHome: home, Model: "offline/fixture", ShadowDir: root, MCPCommand: commands})
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range spec.Env {
				args = append(args, "--setenv", k, v)
			}
			// A private loopback model captures exactly the tools the model sees.
			relay := filepath.Join(root, "model.py")
			if err := os.WriteFile(relay, []byte(`import os,json,threading,subprocess,sys
from http.server import HTTPServer,BaseHTTPRequestHandler
class Model(BaseHTTPRequestHandler):
 def log_message(self,*args):pass
 def do_GET(self):self.send_error(404)
 def do_POST(self):
  body=json.loads(self.rfile.read(int(self.headers["Content-Length"])))
  names=[t.get("function",t).get("name",t.get("type")) for t in body.get("tools",[])]
  with open("model-tools","w") as f:json.dump(names,f)
  self.send_response(200)
  self.send_header("Content-Type","text/event-stream")
  self.end_headers()
  chunk={"id":"test","object":"chat.completion.chunk","model":"fixture","created":1,"choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}
  if "yesterday-unique" in str(body["messages"]) and "continue-today" in str(body["messages"]):
   open("resumed","w").close()
  for marker in ("SKILL-BODY","CONTEXT-MARKER"):
   if marker in str(body["messages"]):
    open(marker,"w").close()
  if "from-workspace" in str(body["messages"]):
   open("read-confirmed","w").close()
  elif not os.path.exists("asked") and names:
   open("asked","w").close()
   chunk["choices"][0].update(finish_reason="tool_calls",delta={"role":"assistant","tool_calls":[{"index":0,"id":"call_example","type":"function","function":{"name":names[0],"arguments":"{}"}}]})
  self.wfile.write(("data: "+json.dumps(chunk)+"\n\ndata: [DONE]\n\n").encode())
srv=HTTPServer(("127.0.0.1",0),Model)
threading.Thread(target=srv.serve_forever,daemon=True).start()
folder=os.path.join(os.environ["HOME"],"."+sys.argv[1],"agent")
os.makedirs(folder,exist_ok=True)
model={"id":"fixture","name":"fixture","reasoning":False,"contextWindow":64000,"maxTokens":1000,"input":["text"],"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0}}
provider={"baseUrl":"http://127.0.0.1:%d/v1"%srv.server_port,"api":"openai-completions","apiKey":"sk-test-offline","models":[model]}
with open(os.path.join(folder,"models."+("json" if sys.argv[1]=="pi" else "yml")),"w") as f:json.dump({"providers":{"offline":provider}},f)
sys.exit(subprocess.call(sys.argv[2:]))
`), 0600); err != nil {
				t.Fatal(err)
			}
			args = append(args, "--", "/usr/bin/python3", relay, agent, spec.Binary)
			args = append(args, spec.Args...)
			var session any
			launch := func(restore bool) {
				child, stop := context.WithCancel(ctx)
				defer stop()
				cmd := exec.CommandContext(child, "bwrap", args...)
				in, _ := cmd.StdinPipe()
				out, _ := cmd.StdoutPipe()
				cmd.Stderr = os.Stderr
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				defer func() { in.Close(); stop(); cmd.Wait() }()
				scanner := bufio.NewScanner(out)
				scanner.Buffer(nil, 8<<20)
				methods := []string{"initialize", "session/new", "session/prompt"}
				if !restore {
					methods = append(methods, "session/prompt")
				}
				for i, method := range methods {
					params := map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}
					if i == 1 {
						params = map[string]any{"cwd": root, "mcpServers": []any{map[string]any{"name": "remote", "command": commands[0], "args": commands[1:], "env": []any{}}}}
					}
					if restore && i == 1 {
						method = "session/load"
						params["sessionId"] = session
					}
					if i >= 2 {
						prompt := "yesterday-unique"
						if i == 3 {
							prompt = "/skill:probe go"
						}
						if restore {
							prompt = "continue-today"
						}
						params = map[string]any{"sessionId": session, "prompt": []any{map[string]string{"type": "text", "text": prompt}}}
					}
					msg, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": i, "method": method, "params": params})
					fmt.Fprintln(in, string(msg))
					for {
						if !scanner.Scan() {
							t.Fatal("adapter exited before", method)
						}
						var m map[string]any
						if err := json.Unmarshal(scanner.Bytes(), &m); err != nil {
							t.Fatal(err)
						}
						if m["method"] == "session/request_permission" {
							answer, _ := json.Marshal(map[string]any{"id": m["id"], "jsonrpc": "2.0", "result": map[string]any{"outcome": map[string]string{"outcome": "cancelled"}}})
							fmt.Fprintln(in, string(answer))
						}
						if m["id"] == float64(i) {
							if !restore && i == 1 && m["result"] != nil {
								session = m["result"].(map[string]any)["sessionId"]
							}
							if m["error"] != nil {
								t.Fatal(m["error"])
							}
							break
						}
					}
				}
			}
			launch(false)
			for i := 0; i < 50; i++ {
				if _, err := os.Stat(marker); err == nil {
					tools, err := os.ReadFile(filepath.Join(root, "model-tools"))
					if err != nil {
						t.Fatal(err)
					}
					t.Logf("native model tools: %s", tools)
					files, _ := filepath.Glob(filepath.Join(home, "."+agent, "agent", "sessions", "*", "*.jsonl"))
					if len(files) != 1 || !strings.HasSuffix(files[0], fmt.Sprintf("_%v.jsonl", session)) {
						t.Fatalf("missing native history for %v: %v", session, files)
					}
					if _, err := os.Stat(filepath.Join(root, "read-confirmed")); err != nil {
						t.Error("model did not receive tool result")
					}
					for _, text := range []string{"CONTEXT-MARKER", "SKILL-BODY"} {
						if _, err := os.Stat(filepath.Join(root, text)); err != nil {
							t.Errorf("model did not receive %s", text)
						}
					}
					expected := `["mcp__remote__read"]`
					if agent == "omp" {
						expected = `["mcp__remote_read"]`
					}
					if string(tools) != expected {
						t.Fatalf("unexpected tools: %s", tools)
					}
					// Only the native JSONL survives the first lease.
					if err := os.Rename(home, home+"-first"); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(filepath.Dir(files[0]), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(strings.Replace(files[0], home, home+"-first", 1), files[0]); err != nil {
						t.Fatal(err)
					}
					launch(true)
					if _, err := os.Stat(filepath.Join(root, "resumed")); err != nil {
						t.Fatal("new process lost the prior prompt")
					}
					return
				}
				time.Sleep(100 * time.Millisecond)
			}
			t.Fatal("adapter did not discover the MCP shim")
		})
	}
}
