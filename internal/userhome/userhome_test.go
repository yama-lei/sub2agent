package userhome

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/yama-lei/sub2agent/internal/proto"
)

func newHome(t *testing.T) *Home {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.For("u1")
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func write(t *testing.T, h *Home, p, content string) []string {
	t.Helper()
	notes, err := h.Write(p, []byte(content))
	if err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return notes
}

func load(t *testing.T, h *Home, agent string) *Profile {
	t.Helper()
	p, err := h.Load(agent)
	if err != nil {
		t.Fatalf("%s: %v", agent, err)
	}
	return p
}

func TestHomeRefusesPathsOutsideItsLayout(t *testing.T) {
	h := newHome(t)
	for _, p := range []string{
		"", "/etc/passwd", "../u2/.claude/settings.json", ".claude/../../x", ".claude/skills/../settings.json",
		".claude/settings.local.json", ".claude/.credentials.json", ".codex/auth.json", ".claude.json", ".bashrc",
		".claude/commands/run.sh", ".agents/skills/x", ".agents/skills/.x/SKILL.md", `.claude\settings.json`, "a\nb",
	} {
		if _, err := h.Write(p, []byte("{}")); err == nil {
			t.Errorf("wrote %q", p)
		}
		if _, err := h.Read(p); err == nil {
			t.Errorf("read %q", p)
		}
	}
	for _, id := range []string{"", "..", "a/b", ".", "../u1"} {
		if _, err := h.s.For(id); err == nil {
			t.Errorf("user id %q accepted", id)
		}
	}
}

// Nothing writes links, but one that is there must lead nowhere.
func TestHomeDoesNotFollowLinks(t *testing.T) {
	h := newHome(t)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	write(t, h, ".agents/skills/s/SKILL.md", "hi")
	if err := os.Symlink(secret, filepath.Join(h.dir, ".agents/skills/s/link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(secret), filepath.Join(h.dir, ".agents/skills/s/dir")); err != nil {
		t.Fatal(err)
	}
	p := load(t, h, "claude")
	for _, rel := range []string{"link", "dir/secret", "../s/link", "../../../.claude/settings.json"} {
		arg, _ := json.Marshal(map[string]string{"skill": "s", "path": rel})
		if text, err := p.ReadSkill(arg); err == nil {
			t.Errorf("%s was read: %s", rel, text)
		}
	}
}

func TestSettingsAreSplitIntoUsedAndUnused(t *testing.T) {
	h := newHome(t)
	notes := write(t, h, ".claude/settings.json", `{
		"autoCompactEnabled": false, "autoCompactWindow": 200000,
		"hooks": {"Stop": []}, "apiKeyHelper": "/bin/x", "env": {"A": "b"},
		"permissions": {"defaultMode": "acceptEdits", "allow": ["Bash(npm test)", "Bash"], "additionalDirectories": ["/"]}
	}`)
	p := load(t, h, "claude")
	if want := map[string]any{"autoCompactEnabled": false, "autoCompactWindow": int64(200000)}; !reflect.DeepEqual(p.Settings, want) {
		t.Errorf("settings = %v", p.Settings)
	}
	if p.Permissions != (Permissions{Edit: "allow", Shell: "allow"}) {
		t.Errorf("permissions = %+v", p.Permissions)
	}
	for _, k := range []string{"hooks", "apiKeyHelper", "env", "Bash(npm test)", "additionalDirectories"} {
		if !strings.Contains(strings.Join(notes, "\n"), k) {
			t.Errorf("%s is ignored without a word: %v", k, notes)
		}
	}
}

func TestRestrictionThatCannotBeKeptIsRefused(t *testing.T) {
	h := newHome(t)
	for p, contents := range map[string][]string{
		".claude/settings.json": {
			`{"permissions":{"deny":["Bash(rm:*)"]}}`, `{"permissions":{"ask":["Read"]}}`, `{"permissions":{"defaultMode":"dontAsk"}}`,
			`{"permissions":{"deny":"Bash"}}`, `{"autoCompactEnabled":"no"}`, `{"autoCompactWindow":5}`, `{`, `[]`, `null`, `{} {}`,
		},
		".codex/config.toml":             {`approval_policy = "sometimes"`, `approval_policy = "untrusted"`, `approval_policy = {granular = {}}`, `model_auto_compact_token_limit = "x"`, `x`},
		".config/opencode/opencode.json": {`{"permission":{"bash":{"rm *":"deny"}}}`, `{"permission":{"webfetch":"deny"}}`, `{"permission":"maybe"}`},
		".pi/agent/settings.json":        {`{"compaction":{"enabled":1}}`},
		PermissionsFile:                  {`{"edit":"yes"}`},
	} {
		for _, c := range contents {
			if _, err := h.Write(p, []byte(c)); err == nil {
				t.Errorf("%s took %s", p, c)
			}
		}
	}
	// One that got there another way stops the session.
	write(t, h, PermissionsFile, `{}`)
	if err := os.WriteFile(filepath.Join(h.dir, PermissionsFile), []byte(`{"shell":"never"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Load("codex"); err == nil {
		t.Error("loaded a broken permissions file")
	}
}

func TestPermissionsOfEachAgent(t *testing.T) {
	allow, ask := Permissions{"allow", "allow"}, Permissions{"ask", "ask"}
	for _, tc := range []struct {
		global, agent, file, own string
		want                     Permissions
	}{
		{`{}`, "claude", ".claude/settings.json", `{"permissions":{"defaultMode":"bypassPermissions"}}`, allow},
		{`{}`, "claude", ".claude/settings.json", `{"permissions":{"defaultMode":"bypassPermissions","deny":["Bash"]}}`, Permissions{"allow", "deny"}},
		{`{}`, "claude", ".claude/settings.json", `{"permissions":{"allow":["Write"],"deny":["mcp__remote__Bash"]}}`, Permissions{"", "deny"}},
		{`{"edit":"allow","shell":"allow"}`, "claude", ".claude/settings.json", `{"permissions":{"defaultMode":"default"}}`, ask},
		{`{"edit":"ask","shell":"deny"}`, "claude", ".claude/settings.json", `{"permissions":{"defaultMode":"auto"}}`, Permissions{"auto", "deny"}},
		{`{"edit":"allow"}`, "claude", ".claude/settings.json", `{"permissions":{"defaultMode":"auto","ask":["Bash"]}}`, Permissions{"auto", "ask"}},
		{`{"shell":"deny"}`, "codex", ".codex/config.toml", `approval_policy = "never"`, Permissions{"allow", "deny"}},
		{`{"edit":"allow"}`, "codex", ".codex/config.toml", `approval_policy = "on-request"`, ask},
		{`{}`, "opencode", ".config/opencode/opencode.json", `{"permission":{"*":"allow","bash":"ask"}}`, Permissions{"allow", "ask"}},
		{`{}`, "opencode", ".config/opencode/opencode.json", `{"permission":"deny"}`, Permissions{"deny", "deny"}},
		{`{"edit":"deny"}`, "pi", ".pi/agent/settings.json", `{}`, Permissions{"deny", ""}},
	} {
		h := newHome(t)
		write(t, h, PermissionsFile, tc.global)
		write(t, h, tc.file, tc.own)
		if got := load(t, h, tc.agent).Permissions; got != tc.want {
			t.Errorf("%s over %s = %+v, want %+v", tc.own, tc.global, got, tc.want)
		}
	}
}

func TestSetKeepsTheRestOfTheFile(t *testing.T) {
	h := newHome(t)
	write(t, h, ".codex/config.toml", "# mine\napproval_policy = \"never\" # fast\n\n[mcp_servers.x]\nmodel = \"not this one\"\n")
	if _, err := h.Set("codex", map[string]any{"model": "gpt-6", "approval_policy": "on-request", "model_auto_compact_token_limit": float64(90000)}); err != nil {
		t.Fatal(err)
	}
	got, _ := h.Read(".codex/config.toml")
	for _, want := range []string{"# mine\n", "approval_policy = \"on-request\"\n", "model = \"gpt-6\"\n", "model_auto_compact_token_limit = 90000\n", "[mcp_servers.x]\nmodel = \"not this one\"\n"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if _, err := h.Set("codex", map[string]any{"model": nil}); err != nil {
		t.Fatal(err)
	}
	if p := load(t, h, "codex"); p.Settings["model"] != nil || p.Settings["model_auto_compact_token_limit"] != int64(90000) {
		t.Errorf("settings = %v", p.Settings)
	}

	write(t, h, ".claude/settings.json", `{"hooks":{"Stop":[]},"permissions":{"allow":["Edit"]},"big":12345678901234567890}`)
	if _, err := h.Set("claude", map[string]any{"permissions.defaultMode": "plan", "autoCompactEnabled": true}); err != nil {
		t.Fatal(err)
	}
	got, _ = h.Read(".claude/settings.json")
	for _, want := range []string{"hooks", `"Edit"`, `"plan"`, "12345678901234567890"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("no %s in %s", want, got)
		}
	}
	if p := load(t, h, "claude"); p.Mode != "plan" || p.Permissions.Edit != "allow" {
		t.Errorf("profile = %+v", p)
	}
	for _, bad := range []map[string]any{{"hooks": 1}, {"autoCompactEnabled": "x"}, {"permissions.defaultMode": "dontAsk"}} {
		if _, err := h.Set("claude", bad); err == nil {
			t.Errorf("set %v", bad)
		}
	}
}

func TestSkillsAndPluginsReachTheRightAgents(t *testing.T) {
	h := newHome(t)
	imp := func(dir string, files map[string][]byte) {
		t.Helper()
		if err := h.Import(dir, files); err != nil {
			t.Fatal(err)
		}
	}
	imp(".agents/skills/shared", map[string][]byte{"SKILL.md": []byte("shared"), "ref/a.md": []byte("REF"), "bin": {0xff, 0xfe}})
	imp(".agents/skills/both", map[string][]byte{"SKILL.md": []byte("general")})
	imp(".claude/skills/both", map[string][]byte{"SKILL.md": []byte("claude's own")})
	imp(".agents/plugins/kit", map[string][]byte{
		"skills/lint/SKILL.md": []byte("lint"), "commands/go.md": []byte("go"), "agents/rev.md": []byte("rev"),
		"hooks/hooks.json": []byte("{}"), ".mcp.json": []byte("{}"), "README.md": []byte("x"),
	})
	names := func(p *Profile) (out []string) {
		for _, s := range p.Skills {
			out = append(out, s.Name)
		}
		return
	}
	cl, cx := load(t, h, "claude"), load(t, h, "codex")
	if want := []string{"both", "kit-lint", "shared"}; !reflect.DeepEqual(sorted(names(cl)), want) || !reflect.DeepEqual(sorted(names(cx)), want) {
		t.Errorf("claude %v, codex %v", names(cl), names(cx))
	}
	if len(cx.Files) != 0 || len(cl.Files) != 2 {
		t.Errorf("prompt files: codex %v, claude %v", cx.Files, cl.Files)
	}
	for p, want := range map[*Profile]string{cl: "claude's own", cx: "general"} {
		if got, err := p.ReadSkill(json.RawMessage(`{"skill":"both"}`)); err != nil || got != want {
			t.Errorf("skill both = %q, %v", got, err)
		}
	}
	if got, err := cx.ReadSkill(json.RawMessage(`{"skill":"shared","path":"./ref/a.md"}`)); err != nil || got != "REF" {
		t.Errorf("ref/a.md = %q, %v", got, err)
	}
	for _, bad := range []string{`{"skill":"nope"}`, `{"skill":"shared","path":"bin"}`, `{"skill":"shared","path":"x"}`, `[]`} {
		if _, err := cx.ReadSkill(json.RawMessage(bad)); err == nil {
			t.Errorf("%s was answered", bad)
		}
	}
	files, _ := h.List()
	if got := PluginNotes(files)[".agents/plugins/kit"]; !reflect.DeepEqual(got, []string{".mcp.json", "hooks"}) {
		t.Errorf("unused plugin parts = %v", got)
	}

	// Replacing drops what the new folder does not have; a bad one changes nothing.
	imp(".agents/skills/shared", map[string][]byte{"SKILL.md": []byte("v2")})
	if err := h.Import(".agents/skills/shared", map[string][]byte{"x": nil}); err == nil {
		t.Error("imported a skill without SKILL.md")
	}
	if err := h.Import(".agents/skills/shared", map[string][]byte{"SKILL.md": nil, "../../x": nil}); err == nil {
		t.Error("imported a path outside the folder")
	}
	files, _ = h.List()
	if n := slices.IndexFunc(files, func(f File) bool { return strings.Contains(f.Path, "ref/a.md") || strings.HasPrefix(f.Path, ".import") }); n >= 0 {
		t.Errorf("left behind: %s", files[n].Path)
	}
	if err := h.Delete(".agents/skills/shared"); err != nil {
		t.Fatal(err)
	}
	if err := h.Delete(".agents/skills/shared"); err != ErrNotFound {
		t.Errorf("second delete: %v", err)
	}
}

func sorted(s []string) []string { slices.Sort(s); return s }

func TestDeniedToolsAreNotOffered(t *testing.T) {
	h := newHome(t)
	write(t, h, PermissionsFile, `{"shell":"deny","edit":"allow"}`)
	write(t, h, ".agents/skills/s/SKILL.md", "x")
	p := load(t, h, "claude")
	var got []string
	for _, d := range p.Offer([]proto.MCPToolDef{{Name: "Read"}, {Name: "Edit"}, {Name: "Bash"}, {Name: "Unheard"}, {Name: SkillTool, Description: "the client's"}}) {
		got = append(got, d.Name)
		if d.Description == "the client's" {
			t.Error("the client's tool took the name of the server's")
		}
	}
	if want := []string{"Read", "Edit", SkillTool}; !reflect.DeepEqual(got, want) {
		t.Errorf("offered %v", got)
	}
}
