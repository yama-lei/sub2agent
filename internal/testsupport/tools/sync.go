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
	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/syncpolicy"
)

// CollectProjectSync gathers project-level instructions, skills (SKILL.md +
// sibling file index), commands/agents/rules, allowlisted behavioral settings,
// and git status to push to the remote ephemeral shadow workspace. Files for
// which denied is true (the gate's Runtime.Denied) stay here.
func CollectProjectSync(cwd, agent string, cfg config.ProjectConfig, denied func(path string) bool) (*proto.SyncBundlePayload, error) {
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return nil, err
	}
	bundle := &proto.SyncBundlePayload{}

	if cfg.SyncInstructions {
		bundle.Instructions = collectInstructions(absCwd, denied)
		bundle.ExtraFiles = collectExtraWorkflowFiles(absCwd, denied)
	}
	if cfg.SyncSkills {
		bundle.Skills = collectSkills(absCwd, denied)
	}
	if cfg.SyncSafeSettings {
		bundle.SafeSettings = collectSafeSettings(absCwd, agent, denied)
	}
	bundle.GitStatus = collectGitStatus(absCwd)
	return bundle, nil
}

func collectInstructions(cwd string, denied func(string) bool) []proto.SyncFile {
	seen := map[string]bool{}
	var out []proto.SyncFile
	for _, rel := range syncpolicy.InstructionNames() {
		raw, err := readBounded(cwd, denied, filepath.Join(cwd, filepath.FromSlash(rel)))
		if err != nil || strings.TrimSpace(raw) == "" || seen[raw] {
			continue
		}
		seen[raw] = true
		out = append(out, proto.SyncFile{RelPath: rel, Content: raw})
		if len(out) == syncpolicy.MaxInstructions {
			break
		}
	}
	return out
}

func collectExtraWorkflowFiles(cwd string, denied func(string) bool) []proto.SyncFile {
	var out []proto.SyncFile
	for _, r := range syncpolicy.ExtraFileDirs() {
		_ = filepath.WalkDir(filepath.Join(cwd, filepath.FromSlash(r)), func(p string, d fs.DirEntry, err error) error {
			if err != nil || len(out) >= syncpolicy.MaxExtraFiles {
				return filepath.SkipDir
			}
			if d.IsDir() || !d.Type().IsRegular() {
				return nil
			}
			rel, err := filepath.Rel(cwd, p)
			if err != nil {
				return nil
			}
			clean, ok := syncpolicy.ExtraFileAllowed(filepath.ToSlash(rel))
			if !ok {
				return nil
			}
			if raw, err := readBounded(cwd, denied, p); err == nil {
				out = append(out, proto.SyncFile{RelPath: clean, Content: raw})
			}
			return nil
		})
	}
	return out
}

// collectSkills follows a skill that is a link to a directory elsewhere in
// the project. Links go last, so that at the limit they do not displace the
// skills they point at.
func collectSkills(cwd string, denied func(string) bool) []proto.SyncSkill {
	var dirs, links []string
	for _, r := range syncpolicy.SkillRoots() {
		absRoot := filepath.Join(cwd, filepath.FromSlash(r))
		if !realDirInside(cwd, absRoot) {
			continue
		}
		ents, err := os.ReadDir(absRoot)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if e.IsDir() {
				dirs = append(dirs, r+"/"+e.Name())
			} else if e.Type()&fs.ModeSymlink != 0 {
				links = append(links, r+"/"+e.Name())
			}
		}
	}
	var out []proto.SyncSkill
	for _, rel := range append(dirs, links...) {
		dir, ok := syncpolicy.SkillDirAllowed(rel)
		if !ok || len(out) >= syncpolicy.MaxSkills {
			continue
		}
		skillDir := filepath.Join(cwd, filepath.FromSlash(rel))
		md, err := readBounded(cwd, denied, filepath.Join(skillDir, "SKILL.md"))
		if err != nil {
			continue
		}
		realDir, err := filepath.EvalSymlinks(skillDir)
		if err != nil {
			continue
		}
		var files []string
		_ = filepath.WalkDir(realDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() && d.Name() == ".git" {
				return filepath.SkipDir
			}
			rel, err := filepath.Rel(realDir, p)
			if err != nil {
				return nil
			}
			if denied(p) || denied(filepath.Join(skillDir, rel)) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if !d.IsDir() {
				files = append(files, filepath.ToSlash(rel))
			}
			return nil
		})
		sort.Strings(files)
		if len(files) > syncpolicy.MaxSkillFilesListed {
			files = files[:syncpolicy.MaxSkillFilesListed]
		}
		out = append(out, proto.SyncSkill{Dir: dir, SkillMD: md, Files: files})
	}
	return out
}

// collectSafeSettings reads the project's own settings file and keeps only
// the keys the shared sync policy allows for the agent.
func collectSafeSettings(cwd, agent string, denied func(string) bool) map[string]any {
	raw := map[string]any{}
	switch agent {
	case "claude":
		for _, rel := range []string{".claude/settings.json", ".claude/settings.local.json"} {
			data, err := readBounded(cwd, denied, filepath.Join(cwd, filepath.FromSlash(rel)))
			if err != nil {
				continue
			}
			var m map[string]any
			if json.Unmarshal([]byte(data), &m) != nil {
				continue
			}
			for k, v := range m {
				raw[k] = v
			}
		}
	case "codex":
		if data, err := readBounded(cwd, denied, filepath.Join(cwd, ".codex", "config.toml")); err == nil {
			_ = toml.Unmarshal([]byte(data), &raw)
		}
	}
	out := syncpolicy.FilterSafeSettings(agent, raw)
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
	out := strings.TrimSpace(string(st)) + "\n\nRecent commits:\n" + strings.TrimSpace(string(lg))
	if len(out) > syncpolicy.MaxGitStatusBytes {
		out = strings.ToValidUTF8(out[:syncpolicy.MaxGitStatusBytes], "")
	}
	return out
}

// readBounded returns the content of path if it is a regular file (not a
// symlink) within the size bound whose real location is inside root and not denied.
// Following links would upload whatever they point at, such as an SSH key.
func readBounded(root string, denied func(string) bool, path string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > syncpolicy.MaxFileBytes {
		return "", os.ErrNotExist
	}
	if denied(path) || !realDirInside(root, filepath.Dir(path)) {
		return "", os.ErrNotExist
	}
	b, err := os.ReadFile(path)
	if err != nil || len(b) > syncpolicy.MaxFileBytes {
		return "", os.ErrNotExist
	}
	return string(b), nil
}

// realDirInside reports whether dir, with symlinks resolved, is root or
// below it.
func realDirInside(root, dir string) bool {
	rr, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	rd, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	return InsideDir(rr, rd)
}
