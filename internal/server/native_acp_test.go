package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yama-lei/sub2agent/internal/acp"
	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/shim"
	"github.com/yama-lei/sub2agent/internal/userhome"
)

func TestNativeToolRequiresOnePermissionPerWrite(t *testing.T) {
	s := Session{spool: NewSpool(0), native: &nativeControl{pending: map[string]shim.Call{}}}
	if !s.nativeInput([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{}}`)) {
		t.Fatal("new rejected")
	}
	s.nativeOutput([]byte(`{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s"}}`))
	for _, line := range []string{"/mcp reauth", "/export", "/login"} {
		if s.nativeInput(acp.Encode(acp.Request(json.RawMessage("2"), "session/prompt", map[string]any{"sessionId": "s", "prompt": []map[string]string{{"type": "text", "text": line}}}))) {
			t.Fatal(line)
		}
	}
	if !s.nativeInput([]byte(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"text","text":"edit"}]}}`)) {
		t.Fatal("prompt denied")
	}
	s.onMCPCall(shim.Call{ID: "tool", Name: "edit", Arguments: json.RawMessage("{}")})
	frames, _ := s.spool.ReplaySince(3)
	if len(frames) != 1 || !strings.Contains(string(frames[0]), "session/request_permission") {
		t.Fatal("missing permission")
	}
	for id := range s.native.pending {
		raw, _ := json.Marshal(strings.TrimPrefix(id, "s:"))
		answer := acp.Encode(acp.Response(raw, map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": "once"}}))
		s.nativeInput(answer)
		s.nativeInput(answer)
	}
	frames, _ = s.spool.ReplaySince(4)
	if len(frames) != 1 || !strings.Contains(string(frames[0]), "mcp_call") {
		t.Fatal("expected one call")
	}
}

func TestYOLOAsksNothingForNativeAgents(t *testing.T) {
	for _, tool := range []string{"edit", "write", "bash", "Edit", "Write", "Bash"} {
		s := Session{spool: NewSpool(0), user: &userhome.Profile{Mode: userhome.YOLO},
			native: &nativeControl{session: "s", turn: "n:1", pending: map[string]shim.Call{}}}
		s.onMCPCall(shim.Call{ID: "tool", Name: tool, Arguments: json.RawMessage("{}")})
		frames, _ := s.spool.ReplaySince(0)
		if len(frames) != 1 || !strings.Contains(string(frames[0]), "mcp_call") || len(s.native.pending) != 0 {
			t.Errorf("%s was not run at once: %q", tool, frames)
		}
	}
}

// TestNativeSkillCommandsReachPiAndOmp pins skills that pi and omp could not
// run: their commands were neither shown nor accepted.
func TestNativeSkillCommandsReachPiAndOmp(t *testing.T) {
	session := func(agent string) *Session {
		return &Session{agent: agent, spool: NewSpool(0), native: &nativeControl{session: "s", pending: map[string]shim.Call{}}}
	}
	prompt := func(agent string, parts ...string) bool {
		var content []map[string]string
		for _, p := range parts {
			content = append(content, map[string]string{"type": "text", "text": p})
		}
		return session(agent).nativeInput(acp.Encode(acp.Request(json.RawMessage("2"), "session/prompt", map[string]any{"sessionId": "s", "prompt": content})))
	}
	for agent, skills := range map[string]bool{"pi": true, "omp": true, "opencode": false} {
		for _, line := range [][]string{{"/skill:review"}, {"/skill:review the \"diff\"\nin main"}, {"/skill:agents/review"}, {"/skill:review", " now"}} {
			if prompt(agent, line...) != skills {
				t.Errorf("%s: %q accepted: %v", agent, line, !skills)
			}
		}
		if !prompt(agent, "/compact") {
			t.Errorf("%s: /compact refused", agent)
		}
		for _, bad := range [][]string{{"/skill:"}, {"/skill: review"}, {"/skills"}, {"/skill review"}, {"/", "skill:x"}, {"/mcp"}, {"/skill:a", "/mcp"}, {"hi", "/login"}} {
			if prompt(agent, bad...) {
				t.Errorf("%s: %q accepted", agent, bad)
			}
		}
		out := string(session(agent).nativeOutput([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"available_commands_update","availableCommands":[
			{"name":"compact","description":"x"},{"name":"login","description":"x"},{"name":"skill:","description":"x"},
			{"name":"skill:review","description":"Reviews","input":{"hint":"optional arguments"}}]}}}`)))
		for want, has := range map[string]bool{`"compact"`: true, `"skill:review"`: skills, `"Reviews"`: skills, `"optional arguments"`: skills, `"login"`: false, `"skill:"`: false} {
			if strings.Contains(out, want) != has {
				t.Errorf("%s: %s offered: %v, want %v in %s", agent, want, !has, has, out)
			}
		}
	}
}

func TestNativeHistoryMountUsesSessionIDAndDate(t *testing.T) {
	const id = "deadbeef-cafe-4abc-8fff-123456789012"
	for _, agent := range []string{"codex", "pi", "omp"} {
		dir := t.TempDir()
		line := `{"type":"session","id":"` + id + `","timestamp":"2026-01-02T02:03:04.000Z"}`
		if agent == "codex" {
			line = `{"type":"session_meta","payload":{"id":"` + id + `"},"timestamp":"2026-01-02T02:03:04Z"}`
		}
		if agent == "omp" {
			line = `{"type":"title","title":"my task"}` + "\n" + line
		}
		ts := transcripts{agent: agent, files: map[string]*tfile{}, known: map[string]*tfile{id: {sid: id}}, mounts: map[string][]byte{id: []byte(line + "\n")}}
		if err := ts.mount(dir); err != nil {
			t.Fatal(err)
		}
		if len(ts.files) != 1 {
			t.Fatal("no mount", agent)
		}
		for path := range ts.files {
			if _, err := os.Stat(path); err != nil {
				t.Fatal(err)
			}
			if agent == "codex" && (codexRolloutSessionID(path) != id || filepath.Dir(path) != filepath.Join(dir, "2026", "01", "02")) {
				t.Fatal(path)
			}
		}
	}
}

func TestCancelledNativeApprovalCannotRunLater(t *testing.T) {
	s := Session{spool: NewSpool(0), native: &nativeControl{session: "s", turn: "n:1", pending: map[string]shim.Call{}}}
	b, err := shim.NewBridge(nil, s.onMCPCall, s.onMCPDrop, s.onClipReq)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	s.bridge = b
	s.askNative(shim.Call{ID: "tool", Name: "write", Arguments: json.RawMessage("{}")})
	var key string
	for k := range s.native.pending {
		key = strings.TrimPrefix(k, "s:")
	}
	if key == "" {
		t.Fatal("no approval")
	}
	s.nativeInput([]byte(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s"}}`))
	raw, _ := json.Marshal(key)
	s.nativeInput(acp.Encode(acp.Response(raw, map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": "once"}})))
	frames, _ := s.spool.ReplaySince(1)
	for _, f := range frames {
		if strings.Contains(string(f), "mcp_call") {
			t.Fatal("late approval dispatched after cancel")
		}
	}
}

func TestNativeAccountAcceptsOnlyOneProviderAndNoSettings(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{`{"openai":{"type":"api_key","key":"test-key"}}`, true},
		{`{"openai":{"type":"api_key","key":"a"},"anthropic":{"type":"api_key","key":"b"}}`, false},
		{`{"openai":{"type":"api","key":"test-key"}}`, true}, // as opencode writes it
		{`{"openai":{"type":"oauth","key":"test"}}`, false},
		{`{"arbitrary":{"type":"api_key","key":"test"}}`, false},
	} {
		if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(tc.body), 0600); err != nil {
			t.Fatal(err)
		}
		lease := controlplane.AccountLease{ConfigDir: dir}
		if err := nativeAccount(&lease); (err == nil) != tc.valid {
			t.Fatal("unexpected provider validation result", err)
		}
		if tc.valid && (len(lease.Env) != 1 || lease.Env["OPENAI_API_KEY"] != "test-key" || len(lease.Credentials) != 0) {
			t.Fatal("unexpected provider binding")
		}
	}
}

func opencodeSession() *Session {
	return &Session{agent: "opencode", spool: NewSpool(0), native: &nativeControl{session: "s", pending: map[string]shim.Call{}}}
}

// What follows a command goes into its template, where opencode runs
// !`command` and reads @file next to the account's key.
func TestOpencodeCommandArgumentsCannotRunOnTheServer(t *testing.T) {
	for line, ok := range map[string]bool{
		"/review":                                true,
		"/review feat/x":                         true,
		"/review https://github.com/a/b/pull/12": true,
		"/init 先看 docs/guide.md":                 true,
		"/compact":                               true,
		"plain !`id` and @file":                  true, // no template
		"/review !`env`":                         false,
		"/review `env`":                          false,
		"/review !":                              false,
		"/review @/proc/self/environ":            false,
		"/review $1":                             false,
		"/review a\nb":                           false,
		"\uFEFF/review !`env`":                   false, // JavaScript trims it
		"\u2028/review !`env`":                   false,
		"/reviewer":                              false,
		"/compact now":                           false,
		"/share":                                 false,
		"/customize-opencode":                    false,
	} {
		s := opencodeSession()
		raw := acp.Encode(acp.Request(json.RawMessage("2"), "session/prompt", map[string]any{"sessionId": "s", "prompt": []map[string]string{{"type": "text", "text": line}}}))
		if got := s.nativeInput(raw); got != ok {
			t.Errorf("%q: got %v", line, got)
		}
	}
	// Split so that no part is a command by itself.
	s := opencodeSession()
	raw := acp.Encode(acp.Request(json.RawMessage("2"), "session/prompt", map[string]any{"sessionId": "s", "prompt": []map[string]string{{"type": "text", "text": "/rev"}, {"type": "text", "text": "iew !`env`"}}}))
	if s.nativeInput(raw) {
		t.Error("a command in two parts passed")
	}
}

func TestOpencodeCommandsAndTodosAreTranslated(t *testing.T) {
	s := opencodeSession()
	update := func(u string) string {
		return string(s.nativeOutput([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":` + u + `}}`)))
	}
	got := update(`{"sessionUpdate":"available_commands_update","availableCommands":[{"name":"init"},{"name":"review"},{"name":"own"}]}`)
	for _, want := range []string{`"init"`, `"review"`, `"compact"`, `"hint"`} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in %s", want, got)
		}
	}
	if strings.Contains(got, "own") {
		t.Error(got)
	}
	if got := update(`{"sessionUpdate":"tool_call","toolCallId":"t","title":"todowrite","rawInput":{}}`); got != "" {
		t.Error(got)
	}
	todos := `[{"content":"a","status":"in_progress","priority":"high"},{"content":"b","status":"cancelled","priority":"x"}]`
	got = update(`{"sessionUpdate":"tool_call_update","toolCallId":"t","rawInput":{"todos":` + todos + `}}`)
	if !strings.Contains(got, `"plan"`) || !strings.Contains(got, `"in_progress"`) || strings.Contains(got, `"b"`) {
		t.Error(got)
	}
	if got = update(`{"sessionUpdate":"tool_call_update","toolCallId":"t","rawOutput":{"metadata":{"todos":` + todos + `}}}`); got != "" {
		t.Error("the same plan again: " + got)
	}
	// Other calls pass whatever they hold, also those of other agents.
	for _, agent := range []string{"opencode", "pi"} {
		s.agent = agent
		if got := update(`{"sessionUpdate":"tool_call","toolCallId":"o","title":"x","rawInput":"text","rawOutput":[1]}`); !strings.Contains(got, `"o"`) {
			t.Errorf("%s: %q", agent, got)
		}
	}
	s.agent = "opencode"
	for option, ok := range map[string]bool{"model": true, "effort": true, "mode": true, "other": false} {
		if got := s.nativeInput([]byte(`{"jsonrpc":"2.0","id":5,"method":"session/set_config_option","params":{"sessionId":"s","configId":"` + option + `","value":"v"}}`)); got != ok {
			t.Errorf("%s: %v", option, got)
		}
	}
}
