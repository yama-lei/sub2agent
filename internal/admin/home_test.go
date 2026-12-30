package admin

import (
	"net/http"
	"strings"
	"testing"

	"github.com/yama-lei/sub2agent/internal/userhome"
)

func TestHomeIsTheSignedInUsersOwn(t *testing.T) {
	p, _, _ := newPortal(t)
	want := func(code int, method, path string, body any) map[string]any {
		t.Helper()
		got, m := p.do(method, path, body)
		if got != code {
			t.Fatalf("%s %s = %d %v, want %d", method, path, got, m, code)
		}
		return m
	}
	want(http.StatusUnauthorized, "GET", "/api/home", nil)
	want(http.StatusOK, "POST", "/api/login", asAlice)
	want(http.StatusNotFound, "GET", "/api/home", nil) // no data_dir
	var err error
	if p.api.Homes, err = userhome.Open(t.TempDir()); err != nil {
		t.Fatal(err)
	}

	want(http.StatusOK, "PATCH", "/api/home/settings", map[string]any{"agent": "claude", "values": map[string]any{"permissions.defaultMode": "acceptEdits", "autoCompactWindow": 150000}})
	m := want(http.StatusOK, "GET", "/api/home/file?path=.claude/settings.json", nil)
	if s := m["content"].(string); !strings.Contains(s, "acceptEdits") || !strings.Contains(s, "150000") {
		t.Errorf("the form did not write the file: %s", s)
	}
	m = want(http.StatusOK, "PUT", "/api/home/file", map[string]any{"path": ".claude/settings.json", "content": `{"hooks":{},"model":"opus"}`})
	if notes := m["notes"].([]any); len(notes) != 1 {
		t.Errorf("notes = %v", notes)
	}
	want(http.StatusBadRequest, "PUT", "/api/home/file", map[string]any{"path": ".claude/settings.json", "content": `{"permissions":{"deny":["Bash(rm:*)"]}}`})
	want(http.StatusBadRequest, "PUT", "/api/home/file", map[string]any{"path": "../x", "content": ""})
	want(http.StatusOK, "POST", "/api/home/import", map[string]any{"dir": ".agents/skills/s", "files": map[string][]byte{"SKILL.md": []byte("hi")}})
	m = want(http.StatusOK, "GET", "/api/home", nil)
	if files := m["files"].([]any); len(files) != 2 {
		t.Errorf("files = %v", files)
	}

	want(http.StatusOK, "POST", "/api/login", asRoot)
	if files := want(http.StatusOK, "GET", "/api/home", nil)["files"].([]any); len(files) != 0 {
		t.Errorf("another user sees %v", files)
	}
	want(http.StatusNotFound, "GET", "/api/home/file?path=.claude/settings.json", nil)
	want(http.StatusOK, "POST", "/api/login", asAlice)
	want(http.StatusOK, "DELETE", "/api/home/file?path=.agents/skills/s", map[string]any{})
	want(http.StatusNotFound, "DELETE", "/api/home/file?path=.agents/skills/s", map[string]any{})
}
