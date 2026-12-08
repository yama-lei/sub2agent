// Package sandbox prepares ephemeral per-session shadow workspaces, isolated
// account homes, clipboard shims, and OS-level bubblewrap (bwrap) isolation.
package sandbox

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/bayma888/sub2agent/internal/config"
	"github.com/bayma888/sub2agent/internal/drivers"
	"github.com/bayma888/sub2agent/internal/proto"
	"github.com/bayma888/sub2agent/internal/shim"
)

// ProbeBwrap tests whether bwrap can actually create a user namespace on this
// host (e.g. Ubuntu 24.04 AppArmor may block unprivileged uid maps).
func ProbeBwrap(bwrapPath string) error {
	if bwrapPath == "" {
		bwrapPath = "bwrap"
	}
	resolved, err := exec.LookPath(bwrapPath)
	if err != nil {
		return err
	}
	args := []string{"--proc", "/proc", "--dev", "/dev"}
	for _, sysRO := range []string{"/usr", "/bin", "/lib", "/lib64"} {
		if _, err := os.Stat(sysRO); err == nil {
			args = append(args, "--ro-bind", sysRO, sysRO)
		}
	}
	args = append(args, "--", "/bin/true")
	out, err := exec.Command(resolved, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("bwrap probe failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// PrepareShadow populates shadowDir with synced project instructions, skills
// (SKILL.md + remote sibling notes), workflow files, and _xclip-shim wrappers.
func PrepareShadow(shadowDir, localCwd, agent, selfExe, clipFile string, bundle *proto.SyncBundlePayload) (shimBinDir string, err error) {
	if err := os.MkdirAll(shadowDir, 0o700); err != nil {
		return "", err
	}

	// Install xclip / wl-paste wrapper scripts delegating to `sub2agentd _xclip-shim`.
	shimBinDir = filepath.Join(shadowDir, ".s2a-bin")
	if err := os.MkdirAll(shimBinDir, 0o700); err != nil {
		return "", err
	}
	if selfExe != "" && clipFile != "" {
		wrapper := fmt.Sprintf("#!/bin/sh\nexec %q %s \"$@\"\n", selfExe, shim.CommandXclip)
		for _, name := range []string{"xclip", "wl-paste"} {
			p := filepath.Join(shimBinDir, name)
			if err := os.WriteFile(p, []byte(wrapper), 0o755); err != nil {
				return "", err
			}
		}
	}

	// Build combined instructions for CLAUDE.md and AGENTS.md.
	var md strings.Builder
	fmt.Fprintf(&md, "# Remote Workspace (sub2agent)\n\n"+
		"This session runs inside an isolated server shadow folder (`%s`).\n"+
		"The user's real project lives on their local machine at `%s`.\n"+
		"- Perform ALL file reading, editing, searching, and shell commands through the MCP tools of the `remote` server.\n"+
		"  Tool names are the harness's MCP naming of that server (e.g. `mcp__remote__read_file`,\n"+
		"  `remote/read_file`, or `read_file` under the `remote` MCP server); local file/shell tools are disabled.\n"+
		"- Do NOT rely on local server filesystem state; treat `%s` as the project root.\n",
		shadowDir, localCwd, localCwd)

	if bundle != nil {
		if bundle.GitStatus != "" {
			fmt.Fprintf(&md, "\n## Local Git Status\n```\n%s\n```\n", bundle.GitStatus)
		}
		for _, inst := range bundle.Instructions {
			fmt.Fprintf(&md, "\n## Project Instructions (%s)\n\n%s\n", inst.RelPath, inst.Content)
		}
		for _, ef := range bundle.ExtraFiles {
			if dst, ok := safeJoin(shadowDir, ef.RelPath); ok {
				_ = os.MkdirAll(filepath.Dir(dst), 0o700)
				_ = os.WriteFile(dst, []byte(ef.Content), 0o600)
			}
		}
		for _, sk := range bundle.Skills {
			if dst, ok := safeJoin(shadowDir, filepath.Join(sk.Dir, "SKILL.md")); ok {
				note := fmt.Sprintf("> Local skill files at %s/%s/ (access via mcp__remote__* tools):\n> %s",
					strings.TrimRight(localCwd, "/"), sk.Dir, strings.Join(sk.Files, "  "))
				annotated := insertAfterFrontmatter(sk.SkillMD, note)
				_ = os.MkdirAll(filepath.Dir(dst), 0o700)
				_ = os.WriteFile(dst, []byte(annotated), 0o600)
			}
		}
	}

	for _, name := range []string{"CLAUDE.md", "AGENTS.md"} {
		if err := os.WriteFile(filepath.Join(shadowDir, name), []byte(md.String()), 0o600); err != nil {
			return "", err
		}
	}
	return shimBinDir, nil
}

// SeedAccountHome creates an ephemeral per-session account home populated with
// ONLY the leased account's auth material (never host hooks, plugins, or other
// users' transcripts) and pre-trusts shadowDir to skip first-run trust prompts.
func SeedAccountHome(accountHome, shadowDir, srcConfigDir, agent string, creds map[string][]byte) error {
	if err := os.MkdirAll(accountHome, 0o700); err != nil {
		return err
	}
	switch agent {
	case "claude":
		dst := filepath.Join(accountHome, ".claude")
		_ = os.MkdirAll(dst, 0o700)
		if srcConfigDir != "" {
			copyIfExists(filepath.Join(srcConfigDir, ".credentials.json"), filepath.Join(dst, ".credentials.json"))
		}
		seedClaudeJSON(accountHome, dst, shadowDir, srcConfigDir)

	case "codex":
		dst := filepath.Join(accountHome, ".codex")
		_ = os.MkdirAll(dst, 0o700)
		if srcConfigDir != "" {
			copyIfExists(filepath.Join(srcConfigDir, "auth.json"), filepath.Join(dst, "auth.json"))
			copyIfExists(filepath.Join(srcConfigDir, "models_cache.json"), filepath.Join(dst, "models_cache.json"))
			copyIfExists(filepath.Join(srcConfigDir, "installation_id"), filepath.Join(dst, "installation_id"))
			// Carry the account's provider/model setup (its own credentials), but
			// drop host hooks/plugins/marketplaces and pre-trust the shadow dir so
			// codex skips its first-run "choose how to use Codex" + trust dialogs.
			seedCodexConfig(filepath.Join(srcConfigDir, "config.toml"), filepath.Join(dst, "config.toml"), shadowDir)
		}

	case "pi":
		dst := filepath.Join(accountHome, ".pi", "agent")
		_ = os.MkdirAll(dst, 0o700)
		if srcConfigDir != "" {
			for _, f := range []string{"auth.json", "models.json", "models-store.json", "settings.json"} {
				copyIfExists(filepath.Join(srcConfigDir, f), filepath.Join(dst, f))
			}
		}

	case "agy":
		dst := filepath.Join(accountHome, ".gemini", "antigravity-cli")
		_ = os.MkdirAll(dst, 0o700)
		if srcConfigDir != "" {
			// Copy minimal auth/state files (skip huge brain/ and conversations/).
			for _, f := range []string{"settings.json", "installation_id", "jetski_state.pbtxt"} {
				copyIfExists(filepath.Join(srcConfigDir, f), filepath.Join(dst, f))
			}
			// agy gates its first-run wizard (color scheme + terms consent) on this
			// marker; without it the CLI stops at a multi-step TUI wizard.
			copyIfExists(filepath.Join(srcConfigDir, "cache", "onboarding.json"),
				filepath.Join(dst, "cache", "onboarding.json"))
		}

	default:
		if srcConfigDir != "" {
			_ = copyDirLimited(srcConfigDir, filepath.Join(accountHome, "."+agent))
		}
	}

	for rel, data := range creds {
		if dst, ok := safeJoin(accountHome, rel); ok {
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(dst, data, 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}

// seedClaudeJSON extracts oauthAccount from the host's .claude.json (if any),
// sets hasCompletedOnboarding=true, and pre-trusts shadowDir so Claude Code
// starts straight into the interactive prompt without dialogs.
func seedClaudeJSON(accountHome, claudeConfigDir, shadowDir, srcConfigDir string) {
	out := map[string]any{
		"hasCompletedOnboarding":        true,
		"lastOnboardingVersion":         "2.1.339",
		"bypassPermissionsModeAccepted": true,
		"projects": map[string]any{
			shadowDir: map[string]any{
				"hasTrustDialogAccepted": true,
			},
		},
	}
	// Look for oauthAccount in <srcConfigDir>/.claude.json or <srcConfigDir>/../.claude.json.
	candidates := []string{}
	if srcConfigDir != "" {
		candidates = append(candidates,
			filepath.Join(srcConfigDir, ".claude.json"),
			filepath.Join(filepath.Dir(srcConfigDir), ".claude.json"),
		)
	}
	for _, p := range candidates {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			if acct, ok := m["oauthAccount"]; ok {
				out["oauthAccount"] = acct
			}
			if uid, ok := m["userID"]; ok {
				out["userID"] = uid
			}
			break
		}
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return
	}
	// Write both locations since Claude checks $CLAUDE_CONFIG_DIR/.claude.json and $HOME/.claude.json.
	_ = os.WriteFile(filepath.Join(claudeConfigDir, ".claude.json"), b, 0o600)
	_ = os.WriteFile(filepath.Join(accountHome, ".claude.json"), b, 0o600)
}

// seedCodexConfig copies the account's codex config.toml while dropping host
// hooks/plugins/marketplaces (which must never leak into a session) and adds a
// trusted-workspace entry for the shadow dir. Keeping the account's provider and
// auth setup is what makes codex start straight into its prompt instead of its
// first-run "choose how to use Codex" wizard.
func seedCodexConfig(srcPath, dstPath, shadowDir string) {
	var lines []string
	if raw, err := os.ReadFile(srcPath); err == nil {
		skip := false
		for _, line := range strings.Split(string(raw), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "[") {
				key := strings.TrimLeft(trimmed, "[")
				key = strings.TrimLeft(key, "[")
				name := strings.TrimSpace(strings.SplitN(key, ".", 2)[0])
				name = strings.Trim(name, "\"]")
				switch name {
				case "hooks", "plugins", "marketplaces":
					skip = true
				default:
					skip = false
				}
			}
			if !skip {
				lines = append(lines, line)
			}
		}
	}
	// Trust the session shadow workspace so codex does not open a trust dialog.
	if shadowDir != "" {
		lines = append(lines, "", fmt.Sprintf("[projects.%q]", shadowDir), `trust_level = "trusted"`)
	}
	_ = os.MkdirAll(filepath.Dir(dstPath), 0o700)
	_ = os.WriteFile(dstPath, []byte(strings.Join(lines, "\n")), 0o600)
}

func copyIfExists(src, dst string) {
	raw, err := os.ReadFile(src)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(dst), 0o700)
	_ = os.WriteFile(dst, raw, 0o600)
}

// BuildCommand creates the final *exec.Cmd wrapped in bwrap when enabled and supported.
func BuildCommand(cfg config.SandboxConfig, spec *drivers.LaunchSpec, rwPaths, roPaths []string) *exec.Cmd {
	envSlice := buildEnv(spec.Env)

	useBwrap := false
	switch cfg.Engine {
	case "bwrap":
		useBwrap = ProbeBwrap(cfg.BwrapPath) == nil
	case "auto":
		useBwrap = ProbeBwrap(cfg.BwrapPath) == nil
	}

	if useBwrap {
		bwrap := cfg.BwrapPath
		if bwrap == "" {
			bwrap = "bwrap"
		}
		if resolved, err := exec.LookPath(bwrap); err == nil {
			args := []string{
				"--die-with-parent",
				"--unshare-pid",
				"--proc", "/proc",
				"--dev", "/dev",
				"--tmpfs", "/tmp",
			}
			for _, sysRO := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc"} {
				if _, err := os.Stat(sysRO); err == nil {
					args = append(args, "--ro-bind", sysRO, sysRO)
				}
			}
			// Auto-bind binary path & its realpath target (e.g. ~/.local/share/claude or ~/.nvm).
			if binPath, err := exec.LookPath(spec.Binary); err == nil {
				roPaths = append(roPaths, binPath)
				if realBin, err := filepath.EvalSymlinks(binPath); err == nil && realBin != binPath {
					roPaths = append(roPaths, filepath.Dir(realBin))
				}
			}
			seenRO := map[string]bool{}
			for _, p := range roPaths {
				if p == "" || seenRO[p] {
					continue
				}
				seenRO[p] = true
				if _, err := os.Stat(p); err == nil {
					args = append(args, "--ro-bind", p, p)
				}
			}
			for _, p := range rwPaths {
				if p != "" {
					_ = os.MkdirAll(p, 0o700)
					args = append(args, "--bind", p, p)
				}
			}
			args = append(args, "--chdir", spec.WorkDir, "--", spec.Binary)
			args = append(args, spec.Args...)
			cmd := exec.Command(resolved, args...)
			cmd.Env = envSlice
			return cmd
		}
	}

	cmd := exec.Command(spec.Binary, spec.Args...)
	cmd.Dir = spec.WorkDir
	cmd.Env = envSlice
	return cmd
}

func buildEnv(extra map[string]string) []string {
	merged := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			merged[k] = v
		}
	}
	for k, v := range extra {
		merged[k] = v
	}
	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, k+"="+v)
	}
	return out
}

func safeJoin(root, rel string) (string, bool) {
	clean := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.Join(root, clean), true
}

func insertAfterFrontmatter(md, note string) string {
	lines := strings.SplitAfter(md, "\n")
	offset := 0
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		pos := len(lines[0])
		for _, l := range lines[1:] {
			pos += len(l)
			if strings.TrimSpace(l) == "---" {
				offset = pos
				break
			}
		}
	}
	head := md[:offset]
	body := strings.TrimLeft(md[offset:], "\r\n")
	if head == "" {
		return note + "\n\n" + body
	}
	if !strings.HasSuffix(head, "\n") {
		head += "\n"
	}
	return head + "\n" + note + "\n\n" + body
}

func copyDirLimited(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return nil
		}
		if d.IsDir() && (d.Name() == "projects" || d.Name() == "sessions" || d.Name() == "debug" || d.Name() == "brain" || d.Name() == "conversations") {
			return filepath.SkipDir
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		fi, err := d.Info()
		if err != nil || fi.Size() > 2<<20 {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		return os.WriteFile(target, raw, 0o600)
	})
}
