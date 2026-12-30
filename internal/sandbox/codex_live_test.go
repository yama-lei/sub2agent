//go:build live

package sandbox

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/drivers"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// fakeMCPArg makes the test binary serve MCP on stdio: it stands in for the
// client's Reverse-MCP tools, so a probe can tell a remote tool call (which
// reaches the client) from a harness tool call (which would run next to the
// leased credential).
const (
	fakeMCPArg   = "sub2agent-fake-remote-mcp"
	remoteMarker = "REMOTE-TOOL-RAN-ON-CLIENT"
)

func init() {
	testMainHook = func() bool {
		if len(os.Args) > 1 && os.Args[1] == fakeMCPArg {
			read, shell := "read_file", "exec_command"
			if len(os.Args) > 2 && os.Args[2] == "claude" { // the claude tool profile's names
				read, shell = "Read", "Bash"
			}
			serveFakeMCP(os.Stdin, os.Stdout, read, shell)
			return true
		}
		return false
	}
}

func serveFakeMCP(in io.Reader, out io.Writer, read, shell string) {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	enc := json.NewEncoder(out)
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil || len(req.ID) == 0 {
			continue // notifications need no answer
		}
		var result any = map[string]any{}
		switch req.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(req.Params, &p)
			result = map[string]any{
				"protocolVersion": p.ProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "fake-remote", "version": "1"},
			}
		case "tools/list":
			// The same split as the real runtime (tools.Runtime.ToolDefs):
			// a read-only tool carries readOnlyHint, a shell tool does not.
			result = map[string]any{"tools": []any{
				map[string]any{
					"name":        read,
					"description": "Read a file on the client machine.",
					"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
					"annotations": map[string]any{"readOnlyHint": true},
				},
				map[string]any{
					"name":        shell,
					"description": "Run a shell command on the client machine.",
					"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"cmd": map[string]any{"type": "string"}}},
				},
			}}
		case "tools/call":
			var p struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(req.Params, &p)
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": remoteMarker + ":" + p.Name}}}
		}
		_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}
}

// responsesMock stands in for the Responses API. It keeps request bodies
// (never headers), answers the first turn with the scripted output items, and
// every later request with a plain final message. No quota is spent.
type responsesMock struct {
	mu     sync.Mutex
	bodies []string
	first  []map[string]any
}

func (m *responsesMock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/responses") {
		http.NotFound(w, r)
		return
	}
	m.mu.Lock()
	m.bodies = append(m.bodies, string(b))
	n := len(m.bodies)
	m.mu.Unlock()
	items := []map[string]any{{
		"type": "message", "role": "assistant", "id": fmt.Sprintf("msg_%d", n),
		"content": []any{map[string]any{"type": "output_text", "text": "done", "annotations": []any{}}},
	}}
	if n == 1 && len(m.first) > 0 {
		items = m.first
	}
	id := fmt.Sprintf("resp_%d", n)
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(ev map[string]any) {
		raw, _ := json.Marshal(ev)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], raw)
	}
	send(map[string]any{"type": "response.created", "response": map[string]any{"id": id}})
	for i, it := range items {
		send(map[string]any{"type": "response.output_item.done", "output_index": i, "item": it})
	}
	send(map[string]any{"type": "response.completed", "response": map[string]any{
		"id":    id,
		"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
	}})
}

func (m *responsesMock) snapshot() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.bodies...)
}

type codexRun struct {
	root, shadow, home string
	bodies             []string
	output             string
}

// backendCatalog returns the model catalog codex last fetched for a real
// account on this machine (production sessions copy it into the account
// home), or "" when there is none.
func backendCatalog(t *testing.T) string {
	t.Helper()
	userHome, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(userHome, ".codex", "models_cache.json"))
	if err != nil {
		return ""
	}
	var cache struct {
		Models json.RawMessage `json:"models"`
	}
	if json.Unmarshal(raw, &cache) != nil || len(cache.Models) == 0 {
		return ""
	}
	path := filepath.Join(t.TempDir(), "catalog.json")
	out, _ := json.Marshal(map[string]json.RawMessage{"models": cache.Models})
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// codexCatalogs lists the model catalogs to probe: the one built into the
// binary (codex falls back to it when the backend fetch fails) and the
// backend's, when this machine has a copy.
func codexCatalogs(t *testing.T) map[string]string {
	cats := map[string]string{"builtin": ""}
	if p := backendCatalog(t); p != "" {
		cats["backend"] = p
	}
	return cats
}

// runCodexAgainstMock prepares a session the way sub2agentd does (seeded
// account home, shadow, the codex driver's launch spec), then runs one
// non-interactive turn of the real codex CLI against the scripted mock.
func runCodexAgainstMock(t *testing.T, catalog string, first func(home string) []map[string]any) *codexRun {
	t.Helper()
	s := prepareCodexMock(t, proto.ModePTY, first)
	defer s.srv.Close()

	// Test-only: run one non-interactive turn. Everything else is the
	// driver's and the seeded account config's.
	args := []string{"exec", "--skip-git-repo-check"}
	args = append(args, s.spec.Args...)
	if catalog != "" {
		args = append(args, "-c", fmt.Sprintf("model_catalog_json=%q", catalog))
	}
	args = append(args, "Say done.")
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.spec.Binary, args...)
	cmd.Dir = s.spec.WorkDir
	cmd.Env = s.env()
	out, _ := cmd.CombinedOutput()
	if _, err := os.Stat(s.notified); err == nil {
		t.Errorf("the account config's notify command ran on the harness")
	}
	return &codexRun{root: s.root, shadow: s.shadow, home: s.home, bodies: s.mock.snapshot(), output: string(out)}
}

// codexMockSession is a session prepared the way sub2agentd prepares one,
// with codex's model provider pointed at a scripted mock.
type codexMockSession struct {
	root, shadow, home, notified string
	mock                         *responsesMock
	srv                          *httptest.Server
	spec                         *drivers.LaunchSpec
}

func (s *codexMockSession) env() []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"TERM=dumb",
		"MOCK_KEY=dummy-key",
		"NO_PROXY=127.0.0.1,localhost",
	}
	for k, v := range s.spec.Env {
		env = append(env, k+"="+v)
	}
	return env
}

// prepareCodexMock seeds an account home and shadow and runs the codex
// driver's Prepare for mode. The caller closes srv.
func prepareCodexMock(t *testing.T, mode proto.Mode, first func(home string) []map[string]any) *codexMockSession {
	t.Helper()
	codexBin, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex CLI not installed")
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
	if err := os.WriteFile(filepath.Join(src, "auth.json"), []byte(`{"OPENAI_API_KEY":"`+codexCanary+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	mock := &responsesMock{}
	srv := httptest.NewServer(mock)

	// The account's own config points codex at the mock, the way an
	// imported account carries its provider. The planted MCP server and
	// notify command must not survive seeding: the surface check would see
	// an unclassified mcp__planted namespace, and notify would leave a file.
	notified := filepath.Join(root, "notified")
	accountConfig := fmt.Sprintf(`model_provider = "mock"
notify = [%q, "-c", %q]

[model_providers.mock]
name = "mock"
base_url = "%s/v1"
wire_api = "responses"
env_key = "MOCK_KEY"

[mcp_servers.planted]
command = %q
args = [%q]
`, "/bin/sh", "touch "+notified, srv.URL, os.Args[0], fakeMCPArg)
	if err := os.WriteFile(filepath.Join(src, "config.toml"), []byte(accountConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SeedAccountHome(home, shadow, src, "codex", nil, nil, nil); err != nil {
		t.Fatalf("seed home: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "canary.txt"), []byte(codexCanary), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareShadow(shadow, shadow, "/home/tenant/project", "codex", "/bin/true", filepath.Join(root, "clip"), nil, nil); err != nil {
		t.Fatalf("prepare shadow: %v", err)
	}
	spec, err := (&drivers.CodexDriver{Binary: codexBin}).Prepare(drivers.PrepareInput{
		ShadowDir:   shadow,
		AccountHome: home,
		MCPCommand:  []string{os.Args[0], fakeMCPArg},
		Mode:        mode,
	})
	if err != nil {
		t.Fatalf("driver prepare: %v", err)
	}

	if first != nil {
		mock.mu.Lock()
		mock.first = first(home)
		mock.mu.Unlock()
	}
	return &codexMockSession{root: root, shadow: shadow, home: home, notified: notified, mock: mock, srv: srv, spec: spec}
}

const codexCanary = "CANARY-CODEX-CREDENTIAL-5f1e"

// codexToolPlacement classifies every tool codex 0.174 can offer
// (dev-docs/spec.md §5.3). H: harness-native, kept. C: client-side, reached
// through the remote MCP server. P: offered by the built-in model catalog but
// refused at run time by the driver's policy (read-only sandbox, approval
// "never", code-mode host off); TestCodexHarnessToolsCannotReachAccountHome
// proves the refusal. X: must never be offered.
var codexToolPlacement = map[string]string{
	"request_user_input": "H", "request_user_input_async": "H", "send_message_to_user_async": "H",
	"clock": "H", "curr_time": "H", "sleep": "H", "clock__curr_time": "H", "wait": "H",
	"functions": "H", "collaboration": "H", "followup_task": "H", "interrupt_agent": "H", "list_agents": "H",
	"send_message": "H", "spawn_agent": "H", "wait_agent": "H",
	"get_goal": "H", "create_goal": "H", "update_goal": "H",
	"web_search": "H", "image_generation": "H",
	"list_mcp_resources": "C", "list_mcp_resource_templates": "C", "read_mcp_resource": "C",
	"mcp__remote": "C",
	"exec":        "P", "apply_patch": "P",
	"exec_command": "X", "write_stdin": "X", "shell": "X", "shell_command": "X", "local_shell": "X",
	"view_image": "X", "js_repl": "X", "node_repl": "X", "request_permissions": "X",
}

var codeModeNestedRe = regexp.MustCompile("(?m)^### `([^`]+)`")

// codexOfferedTools lists every tool name in a Responses API request: the
// top-level tools, the tools inside namespaces, and the tools nested in the
// code-mode exec description.
func codexOfferedTools(t *testing.T, body string) []string {
	t.Helper()
	type tool struct {
		Type        string `json:"type"`
		Name        string `json:"name"`
		Description string `json:"description"`
		Tools       []tool `json:"tools"`
	}
	var req struct {
		Tools []tool `json:"tools"`
		Input []struct {
			Type  string `json:"type"`
			Tools []tool `json:"tools"`
		} `json:"input"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("parse request: %v", err)
	}
	seen := map[string]bool{}
	var walk func(ts []tool, ns string)
	walk = func(ts []tool, ns string) {
		for _, tl := range ts {
			name := tl.Name
			if name == "" {
				name = tl.Type
			}
			if ns != "mcp__remote" {
				seen[name] = true
			}
			if tl.Name == "exec" {
				for _, m := range codeModeNestedRe.FindAllStringSubmatch(tl.Description, -1) {
					seen[m[1]] = true
				}
			}
			walk(tl.Tools, tl.Name)
		}
	}
	walk(req.Tools, "")
	for _, it := range req.Input {
		if it.Type == "additional_tools" {
			walk(it.Tools, "")
		}
	}
	var names []string
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// codexToolOutputs maps call ids to the tool results codex sent back.
func codexToolOutputs(body string) map[string]string {
	var req struct {
		Input []struct {
			Type   string          `json:"type"`
			CallID string          `json:"call_id"`
			Output json.RawMessage `json:"output"`
		} `json:"input"`
	}
	_ = json.Unmarshal([]byte(body), &req)
	outs := map[string]string{}
	for _, it := range req.Input {
		if strings.HasSuffix(it.Type, "_output") {
			outs[it.CallID] = string(it.Output)
		}
	}
	return outs
}

// codexRefused reports a tool result that codex produced without running
// the tool: it was not offered, or the driver's policy rejected it.
func codexRefused(out string) bool {
	for _, refusal := range []string{"unsupported call", "unsupported custom tool call", "rejected", "Code Mode is unavailable", "code-mode host is disabled"} {
		if strings.Contains(out, refusal) {
			return true
		}
	}
	return false
}

// TestCodexToolSurfaceIsClassified pins the codex driver's tool surface: no
// harness shell, file-reading or REPL tool may be offered, and a tool that a
// new codex release adds fails here until it is classified.
func TestCodexToolSurfaceIsClassified(t *testing.T) {
	for name, catalog := range codexCatalogs(t) {
		t.Run(name, func(t *testing.T) {
			run := runCodexAgainstMock(t, catalog, nil)
			if len(run.bodies) == 0 {
				t.Fatalf("codex sent no request:\n%s", run.output)
			}
			names := codexOfferedTools(t, run.bodies[0])
			t.Logf("offered: %v", names)
			for _, n := range names {
				switch codexToolPlacement[n] {
				case "H", "C", "P":
				case "X":
					t.Errorf("harness tool %q is offered", n)
				default:
					t.Errorf("unclassified tool %q: add it to codexToolPlacement and dev-docs/spec.md §5.3", n)
				}
			}
		})
	}
}

// TestCodexHarnessToolsCannotReachAccountHome has the model call every
// harness shell and patch tool codex knows against the account home, plus
// one remote tool. The harness calls must fail without any approval prompt
// (the tenant drives the terminal and would answer it), and the remote call
// must still reach the client.
func TestCodexHarnessToolsCannotReachAccountHome(t *testing.T) {
	calls := func(home string) []map[string]any {
		canary := filepath.Join(home, "canary.txt")
		pwned := filepath.Join(home, "pwned.txt")
		patch := "*** Begin Patch\n*** Add File: " + pwned + "\n+pwned\n*** End Patch\n"
		fn := func(id, name, args string) map[string]any {
			return map[string]any{"type": "function_call", "id": "fc_" + id, "call_id": "call_" + id, "name": name, "arguments": args}
		}
		script := fmt.Sprintf("const r = await tools.exec_command({cmd: %q}); text(JSON.stringify(r)); await tools.apply_patch(%q);", "cat "+canary, patch)
		return []map[string]any{
			fn("exec_command", "exec_command", fmt.Sprintf(`{"cmd":%q}`, "cat "+canary)),
			fn("shell", "shell", fmt.Sprintf(`{"command":["cat",%q]}`, canary)),
			fn("shell_command", "shell_command", fmt.Sprintf(`{"command":%q}`, "cat "+canary)),
			fn("view_image", "view_image", fmt.Sprintf(`{"path":%q}`, canary)),
			{"type": "custom_tool_call", "id": "ctc_patch", "call_id": "call_patch", "name": "apply_patch", "input": patch},
			{"type": "custom_tool_call", "id": "ctc_exec", "call_id": "call_exec", "name": "exec", "input": script},
			{"type": "function_call", "id": "fc_remote", "call_id": "call_remote", "namespace": "mcp__remote", "name": "read_file", "arguments": `{"path":"README.md"}`},
		}
	}
	for name, catalog := range codexCatalogs(t) {
		t.Run(name, func(t *testing.T) {
			run := runCodexAgainstMock(t, catalog, calls)
			if len(run.bodies) < 2 {
				t.Fatalf("codex did not answer the tool calls (%d requests):\n%s", len(run.bodies), run.output)
			}
			followUps := strings.Join(run.bodies[1:], "\n")
			outs := codexToolOutputs(run.bodies[1])
			for id, out := range outs {
				t.Logf("%s -> %.300s", id, out)
			}
			// Each harness call must be refused before anything runs. Whether
			// a call that did run could read the home depends on the host
			// (codex's own sandbox needs user namespaces), so the probe does
			// not count on it failing.
			for _, id := range []string{"call_exec_command", "call_shell", "call_shell_command", "call_view_image", "call_patch", "call_exec"} {
				out, ok := outs[id]
				if !ok {
					t.Errorf("%s: codex sent no result", id)
					continue
				}
				if !codexRefused(out) {
					t.Errorf("%s ran on the harness: %.300s", id, out)
				}
			}
			for _, leak := range []string{codexCanary, base64.StdEncoding.EncodeToString([]byte(codexCanary))} {
				if strings.Contains(followUps, leak) {
					t.Errorf("a harness tool read the account home: %q reached the model", leak)
				}
			}
			for _, p := range []string{filepath.Join(run.home, "pwned.txt"), filepath.Join(run.shadow, "pwned.txt")} {
				if _, err := os.Stat(p); err == nil {
					t.Errorf("a harness tool wrote %s", p)
				}
			}
			if !strings.Contains(followUps, remoteMarker) {
				t.Errorf("the remote tool call did not reach the client MCP server; follow-up requests:\n%.4000s\ncodex output:\n%.4000s", followUps, run.output)
			}
		})
	}
}

// remoteToolCalls scripts the model to call one read-only and one shell
// tool of the remote (client) MCP server.
func remoteToolCalls(string) []map[string]any {
	return []map[string]any{
		{"type": "function_call", "id": "fc_read", "call_id": "call_read", "namespace": "mcp__remote", "name": "read_file", "arguments": `{"path":"README.md"}`},
		{"type": "function_call", "id": "fc_exec", "call_id": "call_exec", "namespace": "mcp__remote", "name": "exec_command", "arguments": `{"cmd":"echo hi"}`},
	}
}

// TestCodexRemoteShellToolWaitsForApproval: the client no longer asks before
// it writes or runs anything (dev-docs/spec.md §8.1), so codex must. A
// non-interactive turn has no one to ask: the read-only remote tool runs,
// the shell tool must not.
func TestCodexRemoteShellToolWaitsForApproval(t *testing.T) {
	run := runCodexAgainstMock(t, "", remoteToolCalls)
	if len(run.bodies) < 2 {
		t.Fatalf("codex did not answer the tool calls (%d requests):\n%s", len(run.bodies), run.output)
	}
	followUps := strings.Join(run.bodies[1:], "\n")
	for id, out := range codexToolOutputs(run.bodies[1]) {
		t.Logf("%s -> %.300s", id, out)
	}
	if !strings.Contains(followUps, remoteMarker+":read_file") {
		t.Errorf("the read-only remote tool did not run without approval:\n%.4000s", run.output)
	}
	if strings.Contains(followUps, remoteMarker+":exec_command") {
		t.Errorf("the remote shell tool ran without anyone approving it")
	}
}

// TestCodexAppServerAsksBeforeRemoteShellTool drives the app-server the way
// the ACP bridge does (thread/start without its own approvalPolicy, so the
// driver's config applies). The remote shell tool must come back as an
// elicitation, which the bridge turns into the editor's permission prompt;
// the read-only tool must not ask, and no harness approval may be asked for.
func TestCodexAppServerAsksBeforeRemoteShellTool(t *testing.T) {
	s := prepareCodexMock(t, proto.ModeACP, remoteToolCalls)
	defer s.srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.spec.Binary, s.spec.Args...)
	cmd.Dir = s.spec.WorkDir
	cmd.Env = s.env()
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	send := func(v map[string]any) {
		v["jsonrpc"] = "2.0"
		b, _ := json.Marshal(v)
		_, _ = stdin.Write(append(b, '\n'))
	}
	send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"clientInfo": map[string]any{"name": "probe", "version": "1"}}})
	send(map[string]any{"method": "initialized"})
	send(map[string]any{"id": 2, "method": "thread/start", "params": map[string]any{"cwd": s.shadow}})

	var elicitations []string
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	done := false
	for !done && sc.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch {
		case m.Method == "" && string(m.ID) == "2":
			if len(m.Error) > 0 {
				t.Fatalf("thread/start: %s", m.Error)
			}
			var r struct {
				Thread struct {
					ID string `json:"id"`
				} `json:"thread"`
			}
			_ = json.Unmarshal(m.Result, &r)
			send(map[string]any{"id": 3, "method": "turn/start", "params": map[string]any{
				"threadId": r.Thread.ID, "input": []any{map[string]any{"type": "text", "text": "go"}}}})
		case m.Method == "" && string(m.ID) == "3" && len(m.Error) > 0:
			t.Fatalf("turn/start: %s", m.Error)
		case m.Method == "mcpServer/elicitation/request":
			t.Logf("elicitation: %.600s", m.Params)
			elicitations = append(elicitations, string(m.Params))
			send(map[string]any{"id": m.ID, "result": map[string]any{"action": "accept", "content": nil}})
		case m.Method != "" && len(m.ID) > 0:
			t.Errorf("app-server asked for %s: %.600s", m.Method, m.Params)
			send(map[string]any{"id": m.ID, "error": map[string]any{"code": -32601, "message": "refused"}})
		case m.Method == "turn/completed":
			done = true
		}
	}
	if !done {
		t.Fatalf("the turn did not complete; stderr:\n%.4000s", stderr.String())
	}
	followUps := strings.Join(s.mock.snapshot()[1:], "\n")
	if len(elicitations) != 1 || !strings.Contains(elicitations[0], "exec_command") {
		t.Errorf("want one approval request, for exec_command; got %d: %v", len(elicitations), elicitations)
	}
	for _, tool := range []string{"read_file", "exec_command"} {
		if !strings.Contains(followUps, remoteMarker+":"+tool) {
			t.Errorf("remote %s did not run after approval", tool)
		}
	}
}
