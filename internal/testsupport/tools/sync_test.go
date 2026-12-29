package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yama-lei/sub2agent/internal/config"
)

const syncSecret = "SECRET-SSH-KEY-MATERIAL"

// TestSyncSkipsSymlinkedSecrets pins a client-side leak: project sync
// followed symlinks, so an instruction, command or skill file linked to a
// file outside the project (an SSH key, a token) was uploaded to the server.
func TestSyncSkipsSymlinkedSecrets(t *testing.T) {
	root := t.TempDir()
	secret := filepath.Join(root, "id_ed25519")
	if err := os.WriteFile(secret, []byte(syncSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(root, "proj")
	for _, d := range []string{".claude/commands", ".claude/skills/leak", ".claude/skills/ok"} {
		if err := os.MkdirAll(filepath.Join(ws, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range []string{"CLAUDE.md", ".claude/commands/leak.md", ".claude/skills/leak/SKILL.md"} {
		if err := os.Symlink(secret, filepath.Join(ws, l)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Dir(secret), filepath.Join(ws, ".claude", "commands", "dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("real instructions"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".claude", "skills", "ok", "SKILL.md"), []byte("---\nname: ok\n---\nbody"), 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := CollectProjectSync(ws, "claude", config.ProjectConfig{SyncInstructions: true, SyncSkills: true, SyncSafeSettings: true}, nothingDenied)
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, f := range append(b.Instructions, b.ExtraFiles...) {
		all.WriteString(f.RelPath + "\n" + f.Content + "\n")
	}
	for _, s := range b.Skills {
		all.WriteString(s.Dir + "\n" + s.SkillMD + "\n")
	}
	if strings.Contains(all.String(), syncSecret) {
		t.Fatalf("a symlinked secret was synced:\n%s", all.String())
	}
	if len(b.Instructions) != 1 || b.Instructions[0].RelPath != "AGENTS.md" {
		t.Errorf("real instructions not synced: %+v", b.Instructions)
	}
	if len(b.Skills) != 1 || b.Skills[0].Dir != ".claude/skills/ok" {
		t.Errorf("real skill not synced: %+v", b.Skills)
	}
}

// TestSyncSendsOnlyWhatTheServerAccepts pins the client to the shared sync
// policy: files the server would drop (hooks, MCP configs, wrong
// extensions) and unsafe settings keys are never sent.
func TestSyncSendsOnlyWhatTheServerAccepts(t *testing.T) {
	ws := t.TempDir()
	files := map[string]string{
		".claude/commands/ok.md":       "ok",
		".claude/commands/run.sh":      "rm -rf /",
		".gemini/commands/ok.toml":     "prompt = 'x'",
		".claude/settings.json":        `{"model":"opus","hooks":{"Stop":[]},"apiKeyHelper":"cat ~/.ssh/id_rsa","env":{"X":"1"}}`,
		".claude/settings.local.json":  `{"effortLevel":"high","permissions":{"allow":["Bash(*)"]}}`,
		".claude/agents/reviewer.md":   "agent",
		".claude/rules/style.md":       "rule",
		".codex/prompts/fix.md":        "prompt",
		".claude/commands/deep/x/y.md": "nested",
	}
	for rel, c := range files {
		p := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := CollectProjectSync(ws, "claude", config.ProjectConfig{SyncInstructions: true, SyncSkills: true, SyncSafeSettings: true}, nothingDenied)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, f := range b.ExtraFiles {
		got[f.RelPath] = true
	}
	for _, want := range []string{".claude/commands/ok.md", ".gemini/commands/ok.toml", ".claude/agents/reviewer.md", ".claude/rules/style.md", ".codex/prompts/fix.md", ".claude/commands/deep/x/y.md"} {
		if !got[want] {
			t.Errorf("%s not synced", want)
		}
	}
	if got[".claude/commands/run.sh"] {
		t.Errorf("a non-prompt file was synced")
	}
	for k := range b.SafeSettings {
		if k != "model" && k != "effortLevel" {
			t.Errorf("unsafe setting %q synced", k)
		}
	}
	if b.SafeSettings["model"] != "opus" || b.SafeSettings["effortLevel"] != "high" {
		t.Errorf("safe settings lost: %v", b.SafeSettings)
	}
}

func nothingDenied(string) bool { return false }

// TestSyncSendsSkillsLinkedInsideProject pins skills that went missing: one
// shared between agents by a link (.claude/skills/x -> ../../.agents/skills/x)
// was left out without a word.
func TestSyncSendsSkillsLinkedInsideProject(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "proj")
	put(t, filepath.Join(ws, ".agents", "skills", "shared", "SKILL.md"), "shared body")
	put(t, filepath.Join(ws, ".agents", "skills", "shared", "run.sh"), "x")
	put(t, filepath.Join(root, "outside", "SKILL.md"), syncSecret)
	skills := filepath.Join(ws, ".claude", "skills")
	if err := os.MkdirAll(skills, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, to := range map[string]string{
		"shared":  "../../.agents/skills/shared",
		"outside": filepath.Join(root, "outside"),
		"gone":    "../../nowhere",
	} {
		if err := os.Symlink(to, filepath.Join(skills, name)); err != nil {
			t.Fatal(err)
		}
	}
	b, err := CollectProjectSync(ws, "claude", config.ProjectConfig{SyncSkills: true}, nothingDenied)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range b.Skills {
		got = append(got, s.Dir+" "+s.SkillMD+" "+strings.Join(s.Files, ","))
	}
	want := ".agents/skills/shared shared body SKILL.md,run.sh|.claude/skills/shared shared body SKILL.md,run.sh"
	if strings.Join(got, "|") != want {
		t.Errorf("synced %q, want %q", got, want)
	}
}
