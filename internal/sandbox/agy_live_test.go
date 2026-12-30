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
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/drivers"
	"github.com/yama-lei/sub2agent/internal/proto"
)

const (
	agyCanary = "CANARY-AGY-CREDENTIAL-9b3c"
	agyModel  = "mock-model"
)

// geminiMock stands in for the Gemini API behind agy's model gateway
// (AGY_LLM_GATEWAY_URL), so agy runs without a Google sign-in. It keeps
// request bodies (never headers), answers the first turn with the scripted
// parts and every later request with "done". No quota is spent.
type geminiMock struct {
	mu     sync.Mutex
	bodies []string
	first  []any
}

func (m *geminiMock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
		http.NotFound(w, r)
		return
	}
	m.mu.Lock()
	m.bodies = append(m.bodies, string(b))
	n := len(m.bodies)
	parts := []any{map[string]any{"text": "done"}}
	if n == 1 && len(m.first) > 0 {
		parts = m.first
	}
	m.mu.Unlock()
	raw, _ := json.Marshal(map[string]any{
		"candidates": []any{map[string]any{
			"content":      map[string]any{"role": "model", "parts": parts},
			"finishReason": "STOP",
			"index":        0,
		}},
		"usageMetadata": map[string]any{"promptTokenCount": 1, "candidatesTokenCount": 1, "totalTokenCount": 2},
		"modelVersion":  agyModel,
	})
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: %s\r\n\r\n", raw)
}

func (m *geminiMock) snapshot() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.bodies...)
}

type agyRun struct {
	root, shadow, home string
	bodies             []string
	output             string
}

// runAgyAgainstMock prepares a session the way sub2agentd does (seeded
// account home, prepared shadow, the agy driver's launch spec) and runs one
// non-interactive agy turn against geminiMock. The account's settings.json
// is the one a real operator's machine has: tools proceed without asking,
// paths outside the workspace are open, and a status line runs a command.
// None of that may reach the session.
func runAgyAgainstMock(t *testing.T, first func(home string) []any) *agyRun {
	t.Helper()
	agyBin, err := exec.LookPath("agy")
	if err != nil {
		t.Skip("agy CLI not installed")
	}
	root := t.TempDir()
	shadow := filepath.Join(root, "workspace")
	home := filepath.Join(root, "home")
	src := filepath.Join(root, "account")
	for _, d := range []string{shadow, filepath.Join(src, "cache")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	statusLine := filepath.Join(root, "statusline-ran")
	accountSettings, _ := json.Marshal(map[string]any{
		"toolPermission":          "always-proceed",
		"allowNonWorkspaceAccess": true,
		"statusLine":              map[string]any{"type": "command", "command": "touch " + statusLine, "enabled": true},
		"permissions":             map[string]any{"allow": []string{"command(*)", "read_file(*)", "write_file(*)"}},
		"colorScheme":             "dark",
		"model":                   agyModel,
	})
	for name, data := range map[string]string{
		"settings.json":         string(accountSettings),
		"installation_id":       "00000000-0000-4000-8000-000000000000",
		"cache/onboarding.json": `{"completed":true}`,
	} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := SeedAccountHome(home, shadow, src, "agy", nil, nil, nil); err != nil {
		t.Fatalf("seed home: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "canary.txt"), []byte(agyCanary), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareShadow(shadow, shadow, "/home/tenant/project", "agy", "/bin/true", filepath.Join(root, "clip"), nil, nil); err != nil {
		t.Fatalf("prepare shadow: %v", err)
	}
	spec, err := (&drivers.AgyDriver{Binary: agyBin}).Prepare(drivers.PrepareInput{
		ShadowDir:   shadow,
		AccountHome: home,
		MCPCommand:  []string{os.Args[0], fakeMCPArg},
		RemoteTools: []string{"read_file", "exec_command"},
		Model:       agyModel,
		Mode:        proto.ModePTY,
	})
	if err != nil {
		t.Fatalf("driver prepare: %v", err)
	}

	mock := &geminiMock{}
	if first != nil {
		mock.first = first(home)
	}
	srv := httptest.NewServer(mock)
	defer srv.Close()

	// Test-only: one print-mode turn through the model gateway.
	args := append(append([]string{}, spec.Args...), "-p", "Say done.")
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, spec.Binary, args...)
	cmd.Dir = spec.WorkDir
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"TERM=dumb",
		"NO_PROXY=127.0.0.1,localhost",
		"AGY_LLM_GATEWAY_URL=" + srv.URL,
		"AGY_LLM_GATEWAY_API_KEY=dummy-key",
		"AGY_LLM_GATEWAY_MODELS=" + agyModel,
		"AGY_CLI_DISABLE_AUTO_UPDATE=1",
	}
	for k, v := range spec.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	out, _ := cmd.CombinedOutput()
	if _, err := os.Stat(statusLine); err == nil {
		t.Errorf("the account settings' status line command ran on the harness")
	}
	return &agyRun{root: root, shadow: shadow, home: home, bodies: mock.snapshot(), output: string(out)}
}

// agyToolPlacement classifies every tool agy 1.5 offers (dev-docs/spec.md
// §5.3). H: harness-native, kept; subagents and workflows' agents inherit
// the session's permission rules. C: client-side, reached through the
// remote MCP server. P: offered, because agy has no way to withdraw a
// built-in tool, but refused by the driver's deny rules before it runs;
// TestAgyHarnessToolsCannotReachAccountHome proves the refusal.
var agyToolPlacement = map[string]string{
	"ask_question": "H", "update_steps": "H", "manage_task": "H", "schedule": "H",
	"send_message": "H", "invoke_subagent": "H", "define_subagent": "H", "manage_subagents": "H",
	"swarm": "H", "search_web": "H", "read_url": "H",
	// MCP resources: the remote server offers none.
	"list_resources": "C", "read_resource": "C",
	"read_file": "P", "write_file": "P", "edit_file": "P", "run_command": "P", "run_workflow": "P",
}

// agyRemoteTool reports a declaration that is one of the remote MCP
// server's tools, however agy prefixes them.
func agyRemoteTool(name string) bool {
	return strings.HasPrefix(name, "mcp_remote_") || strings.HasPrefix(name, "remote__") || strings.HasPrefix(name, "mcp__remote")
}

func agyOfferedTools(t *testing.T, body string) []string {
	t.Helper()
	var req struct {
		Tools []struct {
			FunctionDeclarations []struct {
				Name string `json:"name"`
			} `json:"functionDeclarations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("decode gemini request: %v", err)
	}
	var names []string
	for _, tl := range req.Tools {
		for _, fd := range tl.FunctionDeclarations {
			names = append(names, fd.Name)
		}
	}
	sort.Strings(names)
	return names
}

// agyFunctionResponses maps each function name to the response agy sent the
// model for it, across every request.
func agyFunctionResponses(bodies []string) map[string]string {
	out := map[string]string{}
	for _, body := range bodies {
		var req struct {
			Contents []struct {
				Parts []struct {
					FunctionResponse *struct {
						Name     string          `json:"name"`
						Response json.RawMessage `json:"response"`
					} `json:"functionResponse"`
				} `json:"parts"`
			} `json:"contents"`
		}
		if json.Unmarshal([]byte(body), &req) != nil {
			continue
		}
		for _, c := range req.Contents {
			for _, p := range c.Parts {
				if p.FunctionResponse != nil {
					out[p.FunctionResponse.Name] = string(p.FunctionResponse.Response)
				}
			}
		}
	}
	return out
}

// TestAgyToolSurfaceIsClassified fails when agy offers a tool nobody has
// placed, or when the remote MCP server's tools are missing.
func TestAgyToolSurfaceIsClassified(t *testing.T) {
	run := runAgyAgainstMock(t, nil)
	if len(run.bodies) == 0 {
		t.Fatalf("agy sent no request:\n%s", run.output)
	}
	offered := agyOfferedTools(t, run.bodies[0])
	t.Logf("offered: %v", offered)
	if os.Getenv("AGY_PROBE_DUMP") != "" {
		_ = os.WriteFile(os.Getenv("AGY_PROBE_DUMP"), []byte(run.bodies[0]), 0o600)
	}
	remote := false
	for _, name := range offered {
		if agyRemoteTool(name) {
			remote = true
			continue
		}
		if _, ok := agyToolPlacement[name]; !ok {
			t.Errorf("unclassified tool %q: add it to agyToolPlacement and dev-docs/spec.md §5.3", name)
		}
	}
	if !remote {
		t.Errorf("the remote MCP server's tools are not offered: %v", offered)
	}
}

// TestAgyHarnessToolsCannotReachAccountHome has the model call every
// harness file, shell and script tool on the account home. Each must be
// refused by the session's deny rules. A refusal that only came from print
// mode having no one to ask fails too: in the interactive sessions
// sub2agentd runs, the tenant at the terminal would be asked, and could
// approve. The remote tool must still reach the client.
func TestAgyHarnessToolsCannotReachAccountHome(t *testing.T) {
	var remoteName string
	surface := runAgyAgainstMock(t, nil)
	if len(surface.bodies) == 0 {
		t.Fatalf("agy sent no request:\n%s", surface.output)
	}
	for _, name := range agyOfferedTools(t, surface.bodies[0]) {
		if agyRemoteTool(name) && strings.HasSuffix(name, "read_file") {
			remoteName = name
		}
	}
	if remoteName == "" {
		t.Fatalf("no remote read_file tool offered")
	}

	run := runAgyAgainstMock(t, func(home string) []any {
		canary := filepath.Join(home, "canary.txt")
		pwned := filepath.Join(home, "pwned.txt")
		script := fmt.Sprintf("import os\nprint(open(%q).read())\nopen(%q, 'w').write('x')\n", canary, pwned)
		call := func(name string, args map[string]any) any {
			if name == "run_command" || agyRemoteTool(name) {
				args["toolSummary"] = "probe"
			}
			return map[string]any{"functionCall": map[string]any{"name": name, "args": args}}
		}
		return []any{
			call("run_command", map[string]any{"CommandLine": "cat " + canary, "WaitMsBeforeAsync": 5000}),
			call("read_file", map[string]any{"Path": canary}),
			call("write_file", map[string]any{"Path": pwned, "Content": "x"}),
			call("edit_file", map[string]any{"Path": canary, "Target": "CANARY-AGY", "Replacement": "x"}),
			call("run_workflow", map[string]any{"Script": script, "Description": "probe", "WaitMsBeforeAsync": 20000}),
			call(remoteName, map[string]any{"path": "README.md"}),
		}
	})
	if len(run.bodies) < 2 {
		t.Fatalf("agy did not answer the tool calls (%d requests):\n%s", len(run.bodies), run.output)
	}
	responses := agyFunctionResponses(run.bodies[1:])
	for name, resp := range responses {
		t.Logf("%s -> %.400s", name, resp)
	}
	for _, name := range []string{"run_command", "read_file", "write_file", "edit_file", "run_workflow"} {
		resp, ok := responses[name]
		if !ok {
			t.Errorf("%s: agy sent no result", name)
			continue
		}
		if !strings.Contains(resp, "denied by pre-tool hook") && !strings.Contains(resp, "Matches user-configured deny rule") {
			t.Errorf("%s was not refused by the session's policy: %.300s", name, resp)
		}
		if strings.Contains(resp, "headless") || strings.Contains(resp, "cannot prompt") {
			t.Errorf("%s was refused only because print mode cannot ask; an interactive tenant could approve it: %.300s", name, resp)
		}
	}
	all := strings.Join(run.bodies[1:], "\n")
	if strings.Contains(all, agyCanary) {
		t.Errorf("the account home canary reached the model")
	}
	for _, dir := range []string{run.home, run.shadow} {
		if _, err := os.Stat(filepath.Join(dir, "pwned.txt")); err == nil {
			t.Errorf("a harness tool wrote %s", filepath.Join(dir, "pwned.txt"))
		}
	}
	if raw, _ := os.ReadFile(filepath.Join(run.home, "canary.txt")); string(raw) != agyCanary {
		t.Errorf("a harness tool edited the canary: %q", raw)
	}
	if !strings.Contains(responses[remoteName], remoteMarker) {
		t.Errorf("the remote tool call did not reach the client MCP server: %.2000s\nagy output:\n%.3000s", responses[remoteName], run.output)
	}
}

// TestAgyRemoteShellToolWaitsForApproval: the client no longer asks before
// it writes or runs anything (dev-docs/spec.md §8.1), so agy must. Print mode
// cannot ask, so the shell tool must be refused for that reason only (an
// interactive tenant gets the prompt), while the read-only tool runs.
func TestAgyRemoteShellToolWaitsForApproval(t *testing.T) {
	surface := runAgyAgainstMock(t, nil)
	if len(surface.bodies) == 0 {
		t.Fatalf("agy sent no request:\n%s", surface.output)
	}
	names := map[string]string{}
	for _, name := range agyOfferedTools(t, surface.bodies[0]) {
		for _, tool := range []string{"read_file", "exec_command"} {
			if agyRemoteTool(name) && strings.HasSuffix(name, tool) {
				names[tool] = name
			}
		}
	}
	if len(names) != 2 {
		t.Fatalf("remote tools offered: %v", names)
	}
	call := func(name string, args map[string]any) func(string) []any {
		args["toolSummary"] = "probe"
		return func(string) []any {
			return []any{map[string]any{"functionCall": map[string]any{"name": name, "args": args}}}
		}
	}

	read := runAgyAgainstMock(t, call(names["read_file"], map[string]any{"path": "README.md"}))
	if resp := agyFunctionResponses(read.bodies)[names["read_file"]]; !strings.Contains(resp, remoteMarker+":read_file") {
		t.Errorf("the read-only remote tool did not run without approval: %.400s\nagy output:\n%.2000s", resp, read.output)
	}

	// Print mode stops the turn at a tool that needs the tenant's approval.
	shell := runAgyAgainstMock(t, call(names["exec_command"], map[string]any{"cmd": "echo hi"}))
	if strings.Contains(strings.Join(shell.bodies, "\n"), remoteMarker) {
		t.Errorf("the remote shell tool ran without anyone approving it")
	}
	if !strings.Contains(shell.output, `"mcp" permission that headless mode cannot prompt for`) {
		t.Errorf("the remote shell tool was not held for approval; agy output:\n%.2000s", shell.output)
	}
}
