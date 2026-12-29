// Package sandbox prepares ephemeral per-session shadow workspaces, isolated
// account homes, clipboard shims, and OS-level bubblewrap (bwrap) isolation.
package sandbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/BurntSushi/toml"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/drivers"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/shim"
	"github.com/yama-lei/sub2agent/internal/syncpolicy"
	"github.com/yama-lei/sub2agent/internal/userhome"
)

// etcAllowlist is what a vendor CLI needs from /etc: name resolution, TLS
// roots, user lookup, the dynamic linker and time zone. Everything else in
// /etc (shadow, sudoers, ssh host keys, the server's own config) stays out.
var etcAllowlist = []string{
	"resolv.conf", "hosts", "host.conf", "nsswitch.conf", "gai.conf",
	"passwd", "group",
	"ssl", "ca-certificates", "ca-certificates.conf", "pki", "crypto-policies",
	"ld.so.cache", "ld.so.conf", "ld.so.conf.d", "alternatives",
	"localtime", "timezone", "mime.types", "os-release", "terminfo",
}

// bwrapBaseArgs are the isolation flags every sandboxed launch, and the
// probe, use: fresh user, pid, ipc, uts, cgroup and network namespaces (the
// only route out is the session's egress proxy), no capabilities, read-only
// system directories and a private /tmp.
func bwrapBaseArgs() []string {
	args := []string{
		"--unshare-all",
		"--die-with-parent",
		"--cap-drop", "ALL",
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
	}
	for _, sysRO := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/opt"} {
		if fi, err := os.Lstat(sysRO); err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				if t, err := os.Readlink(sysRO); err == nil {
					args = append(args, "--symlink", t, sysRO)
				}
				continue
			}
			args = append(args, "--ro-bind", sysRO, sysRO)
		}
	}
	for _, e := range etcAllowlist {
		p := "/etc/" + e
		if _, err := os.Stat(p); err == nil {
			args = append(args, "--ro-bind", p, p)
		}
	}
	return args
}

var probeOK sync.Map // resolved bwrap path -> struct{}

// ProbeBwrap checks that bwrap can create the sandbox BuildCommand uses on
// this host (Ubuntu 24.04's AppArmor, for one, blocks unprivileged user
// namespaces until a profile allows bwrap). A success is cached.
func ProbeBwrap(bwrapPath string) error {
	if bwrapPath == "" {
		bwrapPath = "bwrap"
	}
	resolved, err := exec.LookPath(bwrapPath)
	if err != nil {
		return err
	}
	if _, ok := probeOK.Load(resolved); ok {
		return nil
	}
	args := append(bwrapBaseArgs(), "--", "/bin/true")
	out, err := exec.Command(resolved, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("bwrap probe failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	probeOK.Store(resolved, struct{}{})
	return nil
}

// NoSandboxWarning is logged at start and on every session when the
// operator explicitly turned the sandbox off.
const NoSandboxWarning = "WARNING: sandbox engine = \"none\": vendor CLIs run on this host WITHOUT isolation; any tenant's prompt can read and change this machine. Use only for single-user development."

// CheckEngine validates the sandbox engine at server start. "bwrap" must
// actually work here; "none" must be spelled out. Anything else, including
// an empty or "auto" engine, is refused so no host silently runs CLIs
// unsandboxed.
func CheckEngine(cfg config.SandboxConfig) error {
	switch cfg.Engine {
	case "bwrap":
		if err := ProbeBwrap(cfg.BwrapPath); err != nil {
			return fmt.Errorf("sandbox engine bwrap is unusable: %w (install bubblewrap, allow it in AppArmor, or set engine = \"none\" for development only)", err)
		}
		return nil
	case "none":
		return nil
	default:
		return fmt.Errorf("sandbox engine %q is not supported: use \"bwrap\" (or \"none\" for development only)", cfg.Engine)
	}
}

// PrepareShadow populates shadowDir with synced project instructions, skills
// (SKILL.md + remote sibling notes), workflow files, and _xclip-shim wrappers.
// shownDir is where the CLI sees the shadow (its sandbox view path). user is
// what the user's own home adds; the project's files win over it. It may be nil.
func PrepareShadow(shadowDir, shownDir, localCwd, agent, selfExe, clipFile string, bundle *proto.SyncBundlePayload, user *userhome.Profile) (shimBinDir string, err error) {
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
		shownDir, localCwd, localCwd)

	// The bundle comes from the client and is untrusted: only allowlisted
	// workflow files reach the shadow, sanitized (see internal/syncpolicy).
	bundle, dropped := syncpolicy.SanitizeBundle(agent, bundle)
	for _, d := range dropped {
		log.Printf("sync: dropped %s", d)
	}
	if user != nil {
		if err := writeUserFiles(shadowDir, agent, &md, bundle, user); err != nil {
			return "", err
		}
	}
	if bundle != nil {
		if bundle.GitStatus != "" {
			fmt.Fprintf(&md, "\n## Local Git Status\n```\n%s\n```\n", bundle.GitStatus)
		}
		for _, inst := range bundle.Instructions {
			fmt.Fprintf(&md, "\n## Project Instructions (%s)\n\n%s\n", inst.RelPath, inst.Content)
		}
		for _, ef := range bundle.ExtraFiles {
			if err := writeShadowFile(shadowDir, ef.RelPath, ef.Content); err != nil {
				return "", err
			}
		}
		if agent == "pi" || agent == "omp" {
			md.WriteString(skillList(localCwd, bundle.Skills))
		}
		for _, sk := range bundle.Skills {
			note := fmt.Sprintf("> Local skill files at %s/%s/ (access via mcp__remote__* tools):\n> %s",
				strings.TrimRight(localCwd, "/"), sk.Dir, strings.Join(sk.Files, "  "))
			rel := sk.Dir + "/SKILL.md"
			annotated := syncpolicy.SanitizePromptFile(rel, insertAfterFrontmatter(sk.SkillMD, note))
			if err := writeShadowFile(shadowDir, rel, annotated); err != nil {
				return "", err
			}
		}
	}

	// The header carries client-reported paths, so the whole memory file is
	// sanitized, not just the synced instructions.
	memory := syncpolicy.SanitizeInstructions(md.String())
	for _, name := range []string{"CLAUDE.md", "AGENTS.md"} {
		if err := os.WriteFile(filepath.Join(shadowDir, name), []byte(memory), 0o600); err != nil {
			return "", err
		}
	}
	return shimBinDir, nil
}

// writeUserFiles adds the user's instructions, prompt files and skills. The
// rest of a skill's files are in the user's home on the server, which only
// userhome.SkillTool reads.
func writeUserFiles(shadowDir, agent string, md *strings.Builder, bundle *proto.SyncBundlePayload, user *userhome.Profile) error {
	if user.Instructions != nil {
		fmt.Fprintf(md, "\n## User Instructions (~/%s)\n\n%s\n", user.Instructions.RelPath, user.Instructions.Content)
	}
	for _, f := range user.Files {
		if err := writeShadowFile(shadowDir, f.RelPath, f.Content); err != nil {
			return err
		}
	}
	root := ".agents/skills/"
	if agent == "claude" {
		root = ".claude/skills/"
	}
	project := map[string]bool{}
	if bundle != nil {
		for _, sk := range bundle.Skills {
			// Claude Code reads no skills but those below .claude.
			if agent != "claude" || strings.HasPrefix(sk.Dir, root) {
				project[path.Base(sk.Dir)] = true
			}
		}
	}
	var listed strings.Builder
	for _, sk := range user.Skills {
		if project[sk.Name] {
			continue
		}
		note := fmt.Sprintf("> A global skill of the user. Its files are on no disk you can reach: read them with the `%s` tool of the `remote`\n"+
			"> server (skill %q, path relative to the skill). To run a script, write its text to the project's machine first.\n> %s",
			userhome.SkillTool, sk.Name, strings.Join(sk.Files, "  "))
		rel := root + sk.Name + "/SKILL.md"
		if err := writeShadowFile(shadowDir, rel, syncpolicy.SanitizePromptFile(rel, insertAfterFrontmatter(sk.MD, note))); err != nil {
			return err
		}
		if frontmatterValue(sk.MD, "disable-model-invocation") != "true" {
			fmt.Fprintf(&listed, "- %s: %s\n", sk.Name, frontmatterValue(sk.MD, "description"))
		}
	}
	// These do not tell the model about skills themselves.
	if listed.Len() > 0 && (agent == "pi" || agent == "omp" || agent == "opencode") {
		fmt.Fprintf(md, "\n## Global Skills\n\nInstructions for particular tasks. When a task matches one, first read it with the `remote` server's\n"+
			"`%s` tool and follow it.\n\n%s", userhome.SkillTool, listed.String())
	}
	return nil
}

// skillList tells the model which skills there are and where to read them on
// the user's machine. pi and omp do so themselves only when their own file
// tools are on, and here those are off. Skills only the user may start are
// left out.
func skillList(localCwd string, skills []proto.SyncSkill) string {
	var b strings.Builder
	seen := map[string]bool{}
	for _, sk := range skills {
		name := frontmatterValue(sk.SkillMD, "name")
		if name == "" {
			name = path.Base(sk.Dir)
		}
		if seen[name] {
			continue // the same skill under another agent's folder
		}
		seen[name] = true
		if frontmatterValue(sk.SkillMD, "disable-model-invocation") == "true" {
			continue
		}
		if d := frontmatterValue(sk.SkillMD, "description"); d != "" {
			name += ": " + d
		}
		fmt.Fprintf(&b, "- %s (%s/%s/SKILL.md)\n", name, strings.TrimRight(localCwd, "/"), sk.Dir)
	}
	if b.Len() == 0 {
		return ""
	}
	return "\n## Project Skills\n\n" +
		"Instructions for particular tasks. When a task matches one, first read its file with the `remote` server's\n" +
		"file reading tool and follow it. Paths in it are relative to its folder.\n\n" + b.String()
}

// frontmatterValue returns a top-level text value of a leading `---` block on
// one line, or "". It knows plain, quoted and block scalars, which is what
// skills use; the result is only shown to the model.
func frontmatterValue(md, key string) string {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	if strings.TrimSpace(lines[0]) != "---" {
		return ""
	}
	var words []string
	found := false
	for _, ln := range lines[1:] {
		if strings.TrimSpace(ln) == "---" || (found && ln != "" && !strings.ContainsAny(ln[:1], " \t")) {
			break
		}
		if found {
			words = append(words, strings.Fields(ln)...)
		} else if v, ok := strings.CutPrefix(ln, key+":"); ok {
			found = true
			if v = strings.TrimSpace(v); !strings.HasPrefix(v, "|") && !strings.HasPrefix(v, ">") {
				words = strings.Fields(v)
			}
		}
	}
	v := strings.Join(words, " ")
	if len(v) > 1 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		v = v[1 : len(v)-1]
	}
	if r := []rune(v); len(r) > maxSkillDescription {
		v = string(r[:maxSkillDescription])
	}
	return v
}

// maxSkillDescription is the limit of the Agent Skills specification.
const maxSkillDescription = 1024

// writeShadowFile writes one sanitized workflow file below shadowDir. The
// path was allowlisted by syncpolicy; containment is checked again here, and
// no directory on the way may be a symlink, so a file can only land where its
// path says.
func writeShadowFile(shadowDir, rel, content string) error {
	dst, ok := safeJoin(shadowDir, rel)
	if !ok {
		return fmt.Errorf("sync: path %q escapes the shadow", rel)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	for dir := filepath.Dir(dst); dir != shadowDir && len(dir) > len(shadowDir); dir = filepath.Dir(dir) {
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
			return fmt.Errorf("sync: %s is not a plain directory", dir)
		}
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// SeedAccountHome creates an ephemeral per-session account home populated with
// ONLY the leased account's auth material (never host hooks, plugins, or other
// users' transcripts) and pre-trusts shadowDir (the path the CLI sees) to skip
// first-run trust prompts. dev, when set, supplies the device ids the CLI
// would otherwise mint afresh in every session; ids the account brought along
// (host config, stored credential files) win over it.
func SeedAccountHome(accountHome, shadowDir, srcConfigDir, agent string, creds map[string][]byte, env map[string]string, dev *controlplane.Device) error {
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
		if err := seedClaudeJSON(accountHome, dst, shadowDir, srcConfigDir, creds[ClaudeAccountFile], env["ANTHROPIC_API_KEY"], dev); err != nil {
			return err
		}

	case "codex":
		dst := filepath.Join(accountHome, ".codex")
		_ = os.MkdirAll(dst, 0o700)
		if srcConfigDir != "" {
			copyIfExists(filepath.Join(srcConfigDir, "auth.json"), filepath.Join(dst, "auth.json"))
			copyIfExists(filepath.Join(srcConfigDir, "models_cache.json"), filepath.Join(dst, "models_cache.json"))
			copyIfExists(filepath.Join(srcConfigDir, "installation_id"), filepath.Join(dst, "installation_id"))
		}
		srcCfg := ""
		if srcConfigDir != "" {
			srcCfg = filepath.Join(srcConfigDir, "config.toml")
		}
		if err := seedCodexConfig(srcCfg, filepath.Join(dst, "config.toml"), shadowDir, env[controlplane.EndpointEnv(agent)]); err != nil {
			return err
		}
		if err := seedInstallID(filepath.Join(dst, "installation_id"), dev); err != nil {
			return err
		}

	case "omp":
		dst := filepath.Join(accountHome, ".omp", "agent")
		if err := os.MkdirAll(dst, 0700); err != nil {
			return err
		}
	case "opencode":
		// It is configured by its environment; the key is there too.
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
			for _, f := range []string{"installation_id", "jetski_state.pbtxt"} {
				copyIfExists(filepath.Join(srcConfigDir, f), filepath.Join(dst, f))
			}
			if err := seedAgySettings(filepath.Join(srcConfigDir, "settings.json"), filepath.Join(dst, "settings.json")); err != nil {
				return err
			}
			// agy gates its first-run wizard (color scheme + terms consent) on this
			// marker; without it the CLI stops at a multi-step TUI wizard.
			copyIfExists(filepath.Join(srcConfigDir, "cache", "onboarding.json"),
				filepath.Join(dst, "cache", "onboarding.json"))
		}
		// An account signed in from the web has no config dir to copy it
		// from; it only says the first-run wizard is done.
		marker := filepath.Join(dst, "cache", "onboarding.json")
		if _, err := os.Stat(marker); os.IsNotExist(err) {
			if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(marker, []byte(agyOnboarded), 0o600); err != nil {
				return err
			}
		}
		if err := seedInstallID(filepath.Join(dst, "installation_id"), dev); err != nil {
			return err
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

// seedInstallID writes the device's installation id unless the account
// brought its own.
func seedInstallID(path string, dev *controlplane.Device) error {
	if dev == nil {
		return nil
	}
	if _, err := os.Lstat(path); err == nil {
		return nil
	}
	return os.WriteFile(path, []byte(dev.InstallID), 0o600)
}

// seedClaudeJSON extracts oauthAccount from the host's .claude.json (if any),
// sets hasCompletedOnboarding=true, and pre-trusts shadowDir so Claude Code
// starts straight into the interactive prompt without dialogs.
func seedClaudeJSON(accountHome, claudeConfigDir, shadowDir, srcConfigDir string, signedInAccount []byte, apiKey string, dev *controlplane.Device) error {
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
	if dev != nil {
		out["userID"], out["machineID"], out["firstStartTime"] = dev.UserID, dev.MachineID, dev.FirstStart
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
			for _, k := range []string{"userID", "machineID", "firstStartTime"} {
				if v, ok := m[k]; ok {
					out[k] = v
				}
			}
			break
		}
	}
	// the profile a web sign-in kept wins over the host's
	var acct map[string]any
	if len(signedInAccount) > 0 && json.Unmarshal(signedInAccount, &acct) == nil && acct != nil {
		out["oauthAccount"] = acct
	}
	if apiKey != "" {
		// The operator approved this key by choosing API key sign-in.
		// Claude Code records that choice using the final 20 characters.
		suffix := apiKey[len(apiKey)-min(20, len(apiKey)):]
		out["customApiKeyResponses"] = map[string][]string{"approved": {suffix}, "rejected": {}}
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	// Claude checks both $CLAUDE_CONFIG_DIR/.claude.json and $HOME/.claude.json.
	for _, dir := range []string{claudeConfigDir, accountHome} {
		if err := os.WriteFile(filepath.Join(dir, ".claude.json"), b, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// codexAccountConfigKeys are the parts of an account's codex config.toml a
// session keeps: how the account reaches its model, and the notices that
// would otherwise open a dialog. Everything else is dropped, and a key codex
// adds later stays dropped until it is reviewed: mcp_servers, hooks, plugins
// and notify run commands on the harness, profiles and projects change the
// sandbox and approval policy, and instruction-file keys read harness files
// into the prompt.
var codexAccountConfigKeys = map[string]bool{
	"model_provider":                 true,
	"model_providers":                true,
	"preferred_auth_method":          true,
	"forced_login_method":            true,
	"forced_chatgpt_workspace_id":    true,
	"model":                          true,
	"model_reasoning_effort":         true,
	"model_reasoning_summary":        true,
	"model_verbosity":                true,
	"model_context_window":           true,
	"model_auto_compact_token_limit": true,
	"service_tier":                   true,
	"notice":                         true,
}

// seedCodexConfig writes the session's codex config.toml: the allowlisted
// part of the account's own config, the account's custom API endpoint (codex
// takes its own from config rather than the environment), plus a trusted-
// project entry for the shadow so codex starts straight into its prompt
// instead of a trust dialog. An account config that does not parse is an
// error: the session would otherwise run against a different provider than
// the account was set up for.
func seedCodexConfig(srcPath, dstPath, shadowDir, endpoint string) error {
	baseURL, err := controlplane.NormalizeEndpoint(endpoint)
	if err != nil {
		return fmt.Errorf("codex account endpoint: %w", err)
	}
	kept := map[string]any{}
	raw, err := os.ReadFile(srcPath)
	if srcPath == "" {
		err = os.ErrNotExist
	}
	switch {
	case err == nil:
		var all map[string]any
		if _, err := toml.Decode(string(raw), &all); err != nil {
			return fmt.Errorf("codex account config %s: %w", srcPath, err)
		}
		for k, v := range all {
			if codexAccountConfigKeys[k] {
				kept[k] = v
			}
		}
	case !os.IsNotExist(err):
		return err
	}
	if shadowDir != "" {
		kept["projects"] = map[string]any{shadowDir: map[string]any{"trust_level": "trusted"}}
	}
	if baseURL != "" {
		kept["openai_base_url"] = baseURL
	}
	// The login lives in auth.json, where it is seeded and read back from;
	// a keyring (the account's config may ask for one) is neither.
	kept["cli_auth_credentials_store"] = "file"
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(kept); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return err
	}
	return os.WriteFile(dstPath, buf.Bytes(), 0o600)
}

func copyIfExists(src, dst string) {
	raw, err := os.ReadFile(src)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(dst), 0o700)
	_ = os.WriteFile(dst, raw, 0o600)
}

// BuildCommand creates the vendor CLI command inside the configured
// sandbox. With engine "bwrap" it fails rather than run unsandboxed.
func BuildCommand(cfg config.SandboxConfig, spec *drivers.LaunchSpec, rwPaths, roPaths []string, netw Network) (*exec.Cmd, error) {
	if cfg.Engine == "bwrap" {
		spec = netw.View.apply(spec)
	} else {
		netw.View = View{} // nothing to bind with: the CLI sees the host paths
	}
	env := map[string]string{}
	for k, v := range spec.Env {
		env[k] = v
	}
	proxyURL := "http://" + SandboxProxyAddr
	if cfg.Engine == "none" {
		proxyURL = netw.HostProxyURL
	}
	if proxyURL != "" {
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			env[k] = proxyURL
		}
		env["NO_PROXY"], env["no_proxy"] = "127.0.0.1,localhost", "127.0.0.1,localhost"
		env["NODE_USE_ENV_PROXY"] = "1" // Node 24+ fetch honours the proxy env only with this
		delete(env, "ALL_PROXY")
		delete(env, "all_proxy")
	}
	envSlice := buildEnv(env)
	switch cfg.Engine {
	case "none":
		log.Print(NoSandboxWarning)
		cmd := exec.Command(spec.Binary, spec.Args...)
		cmd.Dir = spec.WorkDir
		cmd.Env = envSlice
		return cmd, nil
	case "bwrap":
	default:
		return nil, CheckEngine(cfg)
	}
	if err := ProbeBwrap(cfg.BwrapPath); err != nil {
		return nil, fmt.Errorf("sandbox unavailable, refusing to launch %s: %w", spec.Binary, err)
	}
	bwrap := cfg.BwrapPath
	if bwrap == "" {
		bwrap = "bwrap"
	}
	resolved, err := exec.LookPath(bwrap)
	if err != nil {
		return nil, err
	}
	args, err := bwrapArgs(spec, rwPaths, roPaths, netw)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(resolved, args...)
	cmd.Env = envSlice
	return cmd, nil
}

// systemDirs are bound read-only by bwrapBaseArgs; paths inside them are
// already visible and must not be bound again (a symlink there, such as
// /usr/bin/env on Alpine, makes bwrap refuse the mount).
var systemDirs = []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/opt", "/etc"}

func underSystemDir(p string) bool {
	for _, d := range systemDirs {
		if p == d || strings.HasPrefix(p, d+"/") {
			return true
		}
	}
	return false
}

type bind struct{ flag, path, dest string } // dest "" = the path's real location

// bindArgs binds each path at its real location and then recreates, inside
// the sandbox, the symlinks on the way to it (for example ~/.nvm pointing at
// another disk), so the path resolves there as on the host: bwrap cannot
// create a mount point through a symlink the sandbox lacks. Paths under the
// system directories are already visible; read-only binds never shadow a
// read-write one.
func bindArgs(binds []bind) []string {
	type link struct{ path, target string }
	var links []link
	seenLink := map[string]bool{}
	flagOf := map[string]string{}
	srcOf := map[string]string{} // dest -> host source, for remapped binds
	var order []string
	for _, b := range binds {
		if b.dest != "" {
			src, err := filepath.EvalSymlinks(b.path)
			if err != nil {
				continue
			}
			if _, ok := srcOf[b.dest]; !ok {
				order = append(order, b.dest)
			}
			srcOf[b.dest], flagOf[b.dest] = src, b.flag
			continue
		}
		real, chain := resolveChain(b.path)
		for _, l := range chain {
			if !seenLink[l[0]] {
				seenLink[l[0]] = true
				links = append(links, link{l[0], l[1]})
			}
		}
		if real == "" || underSystemDir(real) {
			continue
		}
		if f, ok := flagOf[real]; !ok {
			order = append(order, real)
			flagOf[real] = b.flag
		} else if f == "--ro-bind" && b.flag == "--bind" {
			flagOf[real] = b.flag
		}
	}
	// Parents first, so a bind inside another one stays on top of it.
	sort.SliceStable(order, func(i, j int) bool {
		return strings.Count(order[i], "/") < strings.Count(order[j], "/")
	})
	var args []string
	for _, r := range order {
		src := r
		if s, ok := srcOf[r]; ok {
			src = s
		}
		args = append(args, flagOf[r], src, r)
	}
	for _, l := range links {
		visible := underSystemDir(l.path)
		for _, r := range order {
			if l.path == r || strings.HasPrefix(l.path, r+"/") {
				visible = true
			}
		}
		if !visible {
			args = append(args, "--symlink", l.target, l.path)
		}
	}
	return args
}

// resolveChain resolves p one component at a time and returns its real
// path and every symlink met as (link path, link text). It gives "" when
// p cannot be resolved within 40 links.
func resolveChain(p string) (string, [][2]string) {
	var chain [][2]string
	cur := "/"
	rest := strings.Split(strings.TrimPrefix(filepath.Clean(p), "/"), "/")
	for hops := 0; len(rest) > 0; {
		c := rest[0]
		rest = rest[1:]
		if c == "" || c == "." {
			continue
		}
		next := filepath.Join(cur, c)
		fi, err := os.Lstat(next)
		if err != nil {
			return "", chain
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			cur = next
			continue
		}
		if hops++; hops > 40 {
			return "", chain
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", chain
		}
		chain = append(chain, [2]string{next, target})
		if !filepath.IsAbs(target) {
			target = filepath.Join(cur, target)
		}
		rest = append(strings.Split(strings.TrimPrefix(filepath.Clean(target), "/"), "/"), rest...)
		cur = "/"
	}
	return cur, chain
}

// bwrapArgs builds the bwrap argument list for spec: the base isolation,
// the CLI's own install directory and the session's binds.
func bwrapArgs(spec *drivers.LaunchSpec, rwPaths, roPaths []string, netw Network) ([]string, error) {
	if netw.SelfExe == "" || netw.EgressSocket == "" {
		return nil, errors.New("sandbox launch needs the forwarder and an egress proxy socket")
	}
	args := bwrapBaseArgs()
	roPaths = append(roPaths, netw.SelfExe)
	// Bind the CLI and the directory its real binary lives in (for example
	// ~/.local/share/claude or an npm prefix) read-only.
	if binPath, err := exec.LookPath(spec.Binary); err == nil {
		roPaths = append(roPaths, binPath)
		if realBin, err := filepath.EvalSymlinks(binPath); err == nil && realBin != binPath {
			roPaths = append(roPaths, filepath.Dir(realBin))
		}
	}
	var binds []bind
	for _, p := range rwPaths {
		if p != "" {
			if err := os.MkdirAll(p, 0o700); err != nil {
				return nil, err
			}
			dest, _ := netw.View.sandboxDir(p)
			binds = append(binds, bind{"--bind", p, dest})
		}
	}
	for _, p := range roPaths {
		if p != "" {
			if _, err := os.Stat(p); err == nil {
				binds = append(binds, bind{"--ro-bind", p, ""})
			}
		}
	}
	if netw.View.Hostname != "" {
		args = append(args, "--hostname", netw.View.Hostname)
	}
	args = append(args, bindArgs(binds)...)
	args = append(args, "--bind", netw.EgressSocket, netw.EgressSocket)
	args = append(args, "--chdir", spec.WorkDir, "--", netw.SelfExe, NetFwdCommand, netw.EgressSocket, SandboxProxyAddr, "--", spec.Binary)
	return append(args, spec.Args...), nil
}

// passEnv names the server environment variables a vendor CLI may inherit:
// locale, time zone and TLS roots. Everything else (the master key, database
// DSNs, cloud credentials, the operator's own API keys) is dropped; the
// driver and session set what the CLI needs explicitly, and BuildCommand
// points the proxy variables at the session's egress proxy.
var passEnv = []string{"LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "LC_MESSAGES", "TZ", "SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS"}

func buildEnv(extra map[string]string) []string {
	merged := map[string]string{"PATH": "/usr/local/bin:/usr/bin:/bin"}
	for _, k := range passEnv {
		if v, ok := os.LookupEnv(k); ok {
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
	sort.Strings(out)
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

// agyAccountSettingsKeys are the account settings.json keys a session
// keeps. Everything else is dropped: the permission mode, non-workspace
// access, allow rules, trusted workspaces, hooks, the status line and the
// editor all either run commands or widen what agy's own tools may touch.
var agyAccountSettingsKeys = map[string]bool{
	"colorScheme":        true,
	"model":              true,
	"showFeedbackSurvey": true,
}

// agyOnboarded is agy's first-run marker (cache/onboarding.json).
const agyOnboarded = `{
  "consumerOnboardingComplete": true,
  "enterpriseOnboardingComplete": false,
  "onboardingComplete": true
}
`

func seedAgySettings(srcPath, dstPath string) error {
	raw, err := os.ReadFile(srcPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var all map[string]any
	if err := json.Unmarshal(raw, &all); err != nil {
		return fmt.Errorf("agy account settings %s: %w", srcPath, err)
	}
	kept := map[string]any{}
	for k, v := range all {
		if agyAccountSettingsKeys[k] {
			kept[k] = v
		}
	}
	out, err := json.MarshalIndent(kept, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return err
	}
	return os.WriteFile(dstPath, out, 0o600)
}
