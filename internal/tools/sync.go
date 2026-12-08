package tools

import (
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/bayma888/sub2agent/internal/config"
	"github.com/bayma888/sub2agent/internal/proto"
)

const (
	maxSyncFileBytes = 512 << 10
	maxSkillListed   = 30
)

var claudeSafeSettingKeys = map[string]bool{
	"model":                 true,
	"effortLevel":           true,
	"alwaysThinkingEnabled": true,
	"outputStyle":           true,
	"language":              true,
}

var codexSafeSettingKeys = map[string]bool{
	"model":                          true,
	"model_reasoning_effort":         true,
	"model_verbosity":                true,
	"web_search":                     true,
	"project_doc_max_bytes":          true,
	"project_doc_fallback_filenames": true,
}

// CollectProjectSync gathers project-level instructions, skills (SKILL.md +
// sibling file index), commands/agents/rules, allowlisted behavioral settings,
// and git status to push to the remote ephemeral shadow workspace.
func CollectProjectSync(cwd, agent string, cfg config.ProjectConfig) (*proto.SyncBundlePayload, error) {
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return nil, err
	}
	bundle := &proto.SyncBundlePayload{}

	if cfg.SyncInstructions {
		bundle.Instructions = collectInstructions(absCwd)
		bundle.ExtraFiles = collectExtraWorkflowFiles(absCwd)
	}
	if cfg.SyncSkills {
		bundle.Skills = collectSkills(absCwd)
	}
	if cfg.SyncSafeSettings {
		bundle.SafeSettings = collectSafeSettings(absCwd, agent)
	}
	bundle.GitStatus = collectGitStatus(absCwd)
	return bundle, nil
}

func collectInstructions(cwd string) []proto.SyncFile {
	names := []string{"CLAUDE.md", "CLAUDE.local.md", filepath.Join(".claude", "CLAUDE.md"), "AGENTS.md", "AGENTS.override.md", "GEMINI.md"}
	seen := map[string]bool{}
	var out []proto.SyncFile
	for _, rel := range names {
		p := filepath.Join(cwd, rel)
		raw, err := readBounded(p)
		if err != nil || strings.TrimSpace(raw) == "" {
			continue
		}
		if seen[raw] {
			continue
		}
		seen[raw] = true
		out = append(out, proto.SyncFile{RelPath: filepath.ToSlash(rel), Content: raw})
	}
	return out
}

func collectExtraWorkflowFiles(cwd string) []proto.SyncFile {
	roots := []string{
		filepath.Join(".claude", "commands"),
		filepath.Join(".claude", "agents"),
		filepath.Join(".claude", "rules"),
		filepath.Join(".codex", "prompts"),
		filepath.Join(".gemini", "commands"),
	}
	var out []proto.SyncFile
	for _, r := range roots {
		abs := filepath.Join(cwd, r)
		_ = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			raw, err := readBounded(p)
			if err != nil {
				return nil
			}
			rel, err := filepath.Rel(cwd, p)
			if err != nil {
				return nil
			}
			out = append(out, proto.SyncFile{RelPath: filepath.ToSlash(rel), Content: raw})
			return nil
		})
	}
	return out
}

func collectSkills(cwd string) []proto.SyncSkill {
	roots := []string{
		filepath.Join(".claude", "skills"),
		filepath.Join(".agents", "skills"),
		filepath.Join(".codex", "skills"),
	}
	var out []proto.SyncSkill
	for _, r := range roots {
		absRoot := filepath.Join(cwd, r)
		ents, err := os.ReadDir(absRoot)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if !e.IsDir() {
				continue
			}
			skillDir := filepath.Join(absRoot, e.Name())
			md, err := readBounded(filepath.Join(skillDir, "SKILL.md"))
			if err != nil {
				continue
			}
			var files []string
			_ = filepath.WalkDir(skillDir, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if d.IsDir() && d.Name() == ".git" {
					return filepath.SkipDir
				}
				if !d.IsDir() {
					if rel, err := filepath.Rel(skillDir, p); err == nil {
						files = append(files, filepath.ToSlash(rel))
					}
				}
				return nil
			})
			sort.Strings(files)
			if len(files) > maxSkillListed {
				files = files[:maxSkillListed]
			}
			out = append(out, proto.SyncSkill{
				Dir:     filepath.ToSlash(filepath.Join(r, e.Name())),
				SkillMD: md,
				Files:   files,
			})
		}
	}
	return out
}

func collectSafeSettings(cwd, agent string) map[string]any {
	out := map[string]any{}
	switch agent {
	case "claude":
		for _, rel := range []string{filepath.Join(".claude", "settings.json"), filepath.Join(".claude", "settings.local.json")} {
			raw, err := os.ReadFile(filepath.Join(cwd, rel))
			if err != nil {
				continue
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) != nil {
				continue
			}
			for k, v := range m {
				if claudeSafeSettingKeys[k] {
					out[k] = v
				}
			}
		}
	case "codex":
		raw, err := os.ReadFile(filepath.Join(cwd, ".codex", "config.toml"))
		if err == nil {
			var m map[string]any
			if toml.Unmarshal(raw, &m) == nil {
				for k, v := range m {
					if codexSafeSettingKeys[k] {
						out[k] = v
					}
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func collectGitStatus(cwd string) string {
	stCmd := exec.Command("git", "status", "--porcelain=v1", "-b")
	stCmd.Dir = cwd
	st, err := stCmd.Output()
	if err != nil || len(st) == 0 {
		return ""
	}
	logCmd := exec.Command("git", "log", "--oneline", "-5")
	logCmd.Dir = cwd
	lg, _ := logCmd.Output()
	return strings.TrimSpace(string(st)) + "\n\nRecent commits:\n" + strings.TrimSpace(string(lg))
}

func readBounded(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() || fi.Size() > maxSyncFileBytes {
		return "", os.ErrNotExist
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
