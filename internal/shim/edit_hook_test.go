package shim

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func editDecision(t *testing.T, callback, input string) string {
	t.Helper()
	var out strings.Builder
	RunEditHook([]string{callback}, strings.NewReader(input), &out)
	var got struct{ Decision string }
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
		t.Fatalf("%q: %v", out.String(), err)
	}
	return got.Decision
}

func TestEditHookAsksUnlessTheModeAndTheFileAreFine(t *testing.T) {
	b, err := NewBridge(nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	call := func(path string) string {
		raw, _ := json.Marshal(map[string]any{"toolCall": map[string]any{"name": "mcp_remote_Edit", "args": map[string]string{"file_path": path}}})
		return string(raw)
	}
	file := b.EditHookArgs()[1]
	if got := editDecision(t, file, call("main.go")); got != "ask" {
		t.Errorf("no mode is known: %s", got)
	}
	accept := true
	b.AllowEdits(func() bool { return accept })
	for _, path := range []string{"main.go", "/work/a/b.rs", `C:\work\main.go`, "../lib/x.go", ".gitignore", ".github/README.md", "environment.ts"} {
		if got := editDecision(t, file, call(path)); got != "allow" {
			t.Errorf("%s: %s", path, got)
		}
	}
	for _, path := range []string{"", ".env", "a/.env.local", ".git/config", ".GIT/hooks/x", `sub\.git\config`, ".git./config",
		".git::$INDEX_ALLOCATION/config", "GIT~1/config", "~/.bashrc", ".vscode/tasks.json", ".gitmodules", "x/.husky/pre-commit"} {
		if got := editDecision(t, file, call(path)); got != "ask" {
			t.Errorf("%q: %s", path, got)
		}
	}
	for _, input := range []string{"", "{", "null", `{"toolCall":{"args":{"file_path":7}}}`, `{"toolCall":{"args":{}}}`} {
		if got := editDecision(t, file, input); got != "ask" {
			t.Errorf("input %q: %s", input, got)
		}
	}
	accept = false
	if got := editDecision(t, file, call("main.go")); got != "ask" {
		t.Errorf("a mode that asks: %s", got)
	}
	accept = true
	if got := editDecision(t, filepath.Join(t.TempDir(), "none"), call("main.go")); got != "ask" {
		t.Errorf("no server: %s", got)
	}
}
