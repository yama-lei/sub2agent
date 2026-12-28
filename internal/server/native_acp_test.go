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

// TestNativeSkillCommandsReachPiAndOmp pins skills that pi and omp could not
// run: their commands were neither shown nor accepted.
func TestNativeSkillCommandsReachPiAndOmp(t *testing.T) {
	prompt := func(parts ...string) bool {
		s := Session{spool: NewSpool(0), native: &nativeControl{session: "s", pending: map[string]shim.Call{}}}
		var content []map[string]string
		for _, p := range parts {
			content = append(content, map[string]string{"type": "text", "text": p})
		}
		return s.nativeInput(acp.Encode(acp.Request(json.RawMessage("2"), "session/prompt", map[string]any{"sessionId": "s", "prompt": content})))
	}
	for _, ok := range [][]string{{"/skill:review"}, {"/skill:review the diff\nin main"}, {"/skill:agents/review"}, {"/skill:review", " now"}, {"/compact"}} {
		if !prompt(ok...) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range [][]string{{"/skill:"}, {"/skill: review"}, {"/skills"}, {"/skill review"}, {"/", "skill:x"}, {"/mcp"}, {"/skill:a", "/mcp"}, {"hi", "/login"}} {
		if prompt(bad...) {
			t.Errorf("%q accepted", bad)
		}
	}

	s := Session{spool: NewSpool(0), native: &nativeControl{session: "s", pending: map[string]shim.Call{}}}
	out := string(s.nativeOutput([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"available_commands_update","availableCommands":[
		{"name":"compact","description":"x"},{"name":"login","description":"x"},{"name":"skill:","description":"x"},
		{"name":"skill:review","description":"Reviews","input":{"hint":"optional arguments"}}]}}}`)))
	for want, has := range map[string]bool{`"compact"`: true, `"skill:review"`: true, `"Reviews"`: true, `"login"`: false, `"skill:"`: false} {
		if strings.Contains(out, want) != has {
			t.Errorf("%s offered: %v, want %v in %s", want, !has, has, out)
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
