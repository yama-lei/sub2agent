package drivers

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/syncpolicy"
)

// Claude Code tool placement (dev-docs/spec.md §5.3). claudeHarnessTools run
// on the harness and stay available: they touch no harness files or shells.
// File and shell tools come back as mcp__remote__* tools that run on the
// client. claudeDisallowedTools repeats every harness file, shell and
// cross-session tool as a deny rule, so a tool list that drifts in a new CLI
// release still cannot reach them.
const (
	claudeHarnessTools    = "Agent,AskUserQuestion,CronCreate,CronDelete,CronList,EnterPlanMode,ExitPlanMode,ReportFindings,ScheduleWakeup,Skill,TaskStop,ToolSearch,WebFetch,WebSearch"
	claudeDisallowedTools = "Bash,PowerShell,Read,Edit,Write,Glob,Grep,NotebookEdit,BashOutput,KillShell,Monitor,LSP,EnterWorktree,ExitWorktree,ListAgents,SendMessage,Workflow,RemoteTrigger,REPL"
)

// RemoteReadOnlyTools are the client's Reverse-MCP tools that only read
// (readOnlyHint in tools.Runtime.ToolDefs, for every tool profile). Each
// harness runs them without asking; every other remote tool writes or runs
// something on the tenant's machine, and the harness asks the tenant first
// with its own permission prompt, because the client does not
// (dev-docs/spec.md §8.1).
var RemoteReadOnlyTools = []string{"Read", "Glob", "Grep", "BashOutput", "read_file", "grep_files", "list_dir"}

// unasked are the tools every harness runs without asking: those, and the one
// the server itself answers (userhome.SkillTool), never the client.
var unasked = append(slices.Clone(RemoteReadOnlyTools), "skill_file")

// yolo is the PermissionMode that asks nothing. What the harness may do on
// the server stays as closed as in any other mode.
const yolo = "yolo"

// claudeAllowedTools lets Claude Code run the read-only remote tools without
// asking.
func claudeAllowedTools() []string {
	var out []string
	for _, n := range unasked {
		out = append(out, "mcp__remote__"+n)
	}
	return out
}

// claudeServerSettings are passed with --settings, which outranks every
// settings file in the shadow and the account home. They switch off what
// would run commands on the harness or reach outside the session.
var claudeServerSettings = map[string]any{
	"disableAllHooks":            true,
	"enableAllProjectMcpServers": false,
	"disableClaudeAiConnectors":  true,
	"autoMemoryEnabled":          false,
}

// ClaudeDriver launches genuine interactive Claude Code in PTY mode so its
// entrypoint stays "cli" (1x subscription quota instead of 2x sdk-cli).
type ClaudeDriver struct {
	Binary    string
	ACPBinary string // claude-agent-acp, for mode "acp"
}

func (d *ClaudeDriver) Name() string               { return "claude" }
func (d *ClaudeDriver) DefaultToolProfile() string { return "claude" }
func (d *ClaudeDriver) SupportsMode(m proto.Mode) bool {
	return m == proto.ModePTY || m == proto.ModeACP
}

func (d *ClaudeDriver) Prepare(in PrepareInput) (*LaunchSpec, error) {
	if len(in.MCPCommand) == 0 {
		return nil, fmt.Errorf("claude driver: MCPCommand is required")
	}
	mcpPath := filepath.Join(in.ShadowDir, "sub2agent-mcp.json")
	mcpCfg := map[string]any{
		"mcpServers": map[string]any{
			"remote": map[string]any{
				"command": in.MCPCommand[0],
				"args":    in.MCPCommand[1:],
			},
		},
	}
	b, err := json.MarshalIndent(mcpCfg, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(mcpPath, b, 0o600); err != nil {
		return nil, err
	}

	// The server owns every settings file Claude Code reads. The project's
	// settings files are written empty so nothing the client synced can sit
	// there; the client's behavioural settings pass the allowlist again (the
	// client is not trusted to have filtered them) and go into the --settings
	// file next to the server's own keys, which win on conflict.
	clDir := filepath.Join(in.ShadowDir, ".claude")
	if err := os.MkdirAll(clDir, 0o700); err != nil {
		return nil, err
	}
	for _, name := range []string{"settings.json", "settings.local.json"} {
		if err := os.WriteFile(filepath.Join(clDir, name), []byte("{}\n"), 0o600); err != nil {
			return nil, err
		}
	}
	settings := map[string]any{}
	for k, v := range in.UserSettings {
		settings[k] = v
	}
	for k, v := range syncpolicy.FilterSafeSettings("claude", in.SafeSettings) {
		settings[k] = v
	}
	for k, v := range claudeServerSettings {
		settings[k] = v
	}
	cfgDir := filepath.Join(in.AccountHome, ".claude")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		return nil, err
	}
	mode := in.PermissionMode
	if mode == yolo {
		mode = "bypassPermissions"
	}
	if mode != "" {
		// claude-agent-acp takes the starting mode from settings files only,
		// and the terminal reads there that its warning was accepted.
		own := map[string]any{"permissions": map[string]any{"defaultMode": mode}}
		if in.PermissionMode == yolo {
			own["skipDangerousModePermissionPrompt"] = true
		}
		b, err := json.Marshal(own)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "settings.json"), b, 0o600); err != nil {
			return nil, err
		}
	}
	sb, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return nil, err
	}
	settingsPath := filepath.Join(cfgDir, "sub2agent-settings.json")
	if err := os.WriteFile(settingsPath, sb, 0o600); err != nil {
		return nil, err
	}

	args := []string{
		"--settings", settingsPath,
		"--mcp-config", mcpPath,
		"--strict-mcp-config",
		"--tools", claudeHarnessTools,
		"--disallowedTools", claudeDisallowedTools,
		"--allowedTools", strings.Join(claudeAllowedTools(), ","),
		"--no-chrome",
	}
	switch mode {
	case "":
	case "bypassPermissions":
		args = append(args, "--dangerously-skip-permissions")
	default:
		args = append(args, "--permission-mode", mode)
	}
	if in.Model != "" {
		args = append(args, "--model", in.Model)
	}
	if in.ResumeID != "" {
		args = append(args, "--resume", in.ResumeID)
	}
	args = append(args, in.ExtraArgs...)

	bin := d.Binary
	if bin == "" {
		bin = "claude"
	}
	env := map[string]string{
		"DISABLE_AUTOUPDATER":             "1",
		"HOME":                            in.AccountHome,
		"CLAUDE_CONFIG_DIR":               cfgDir,
		"ENABLE_CLAUDEAI_MCP_SERVERS":     "false",
		"CLAUDE_CODE_DISABLE_AUTO_MEMORY": "1",
	}
	if in.IsRoot {
		env["IS_SANDBOX"] = "1"
	}
	if in.Mode == proto.ModeACP {
		return d.prepareACP(in, bin, env, settings)
	}
	return &LaunchSpec{
		Binary:  bin,
		Args:    args,
		Env:     env,
		WorkDir: in.ShadowDir,
	}, nil
}

// codexDisabledFeatures are switched off for every codex session
// (dev-docs/spec.md §5.3): the harness shell and image reader, the
// JavaScript host behind code mode's exec tool, and everything that runs or
// installs code or reaches the account owner's connected apps. --disable
// refuses a name codex does not know, so a renamed feature stops the launch
// instead of silently staying on.
var codexDisabledFeatures = []string{
	"shell_tool", "unified_exec", "unified_exec_tty", "shell_snapshot",
	"view_image", "code_mode_host",
	"hooks", "plugins", "remote_plugin", "plugin_sharing",
	"skill_mcp_dependency_install", "workspace_dependencies", "tool_suggest",
	"apps", "memories",
	"browser_use", "browser_use_external", "browser_use_full_cdp_access",
	"computer_use", "in_app_browser", "in_app_local_automation",
	"daemon_auto_start", "daemon_updates",
}

// codexApprovalPolicy asks only for MCP tool approvals. With the remote
// server's "writes" mode that is every remote tool without readOnlyHint
// (writes, patches, shell); sandbox escalations, exec-policy rules,
// permission requests and skill approvals are never asked for.
const codexApprovalPolicy = `approval_policy={granular={mcp_elicitations=true,sandbox_approval=false,rules=false,request_permissions=false,skill_approval=false}}`

// prepareACP runs claude-agent-acp, which drives the claude binary through
// the Agent SDK (dev-docs/spec.md §8.3). The lockdown the PTY launch passes as
// flags goes into _meta.claudeCode.options, which the server puts on every
// session-creating request in place of anything the editor sent.
func (d *ClaudeDriver) prepareACP(in PrepareInput, claudeBin string, env map[string]string, settings map[string]any) (*LaunchSpec, error) {
	claudePath, err := exec.LookPath(claudeBin)
	if err != nil {
		return nil, fmt.Errorf("claude driver: %w", err)
	}
	if claudePath, err = filepath.Abs(claudePath); err != nil {
		return nil, err
	}
	acpBin := d.ACPBinary
	if acpBin == "" {
		acpBin = "claude-agent-acp"
	}
	env["CLAUDE_CODE_EXECUTABLE"] = claudePath
	env["CLAUDE_CODE_ENABLE_PROMPT_SUGGESTION"] = "false"
	options := map[string]any{
		"tools":                           strings.Split(claudeHarnessTools, ","),
		"disallowedTools":                 strings.Split(claudeDisallowedTools, ","),
		"allowedTools":                    claudeAllowedTools(),
		"allowDangerouslySkipPermissions": in.PermissionMode == yolo,
		"settings":                        settings,
		"settingSources":                  []string{"user", "project", "local"},
		"strictMcpConfig":                 true,
		"promptSuggestions":               false,
		"extraArgs":                       map[string]any{"no-chrome": nil},
	}
	if in.Model != "" {
		options["model"] = in.Model
	}
	return &LaunchSpec{
		Binary:  acpBin,
		Args:    append([]string{}, in.ExtraArgs...),
		Env:     env,
		WorkDir: in.ShadowDir,
		ACP:     &ACPLaunch{SessionMeta: map[string]any{"claudeCode": map[string]any{"options": options}}},
	}, nil
}

// CodexDriver launches genuine interactive Codex CLI wired to Reverse-MCP.
type CodexDriver struct {
	Binary string
}

func (d *CodexDriver) Name() string               { return "codex" }
func (d *CodexDriver) DefaultToolProfile() string { return "codex" }
func (d *CodexDriver) SupportsMode(m proto.Mode) bool {
	return m == proto.ModePTY || m == proto.ModeACP
}

func (d *CodexDriver) Prepare(in PrepareInput) (*LaunchSpec, error) {
	if len(in.MCPCommand) == 0 {
		return nil, fmt.Errorf("codex driver: MCPCommand is required")
	}
	acp := in.Mode == proto.ModeACP
	var args []string
	switch {
	case acp:
		// app-server takes the sandbox as config, and the model and the
		// thread to resume per request (internal/acp).
		args = append(args, "app-server", "-c", `sandbox_mode="read-only"`)
	case in.ResumeID != "":
		args = append(args, "resume", in.ResumeID)
	}
	if !acp {
		args = append(args, "--sandbox", "read-only")
	}
	// Harness-side work is refused outright, never offered to the tenant for
	// approval: the tenant drives the terminal and would approve it. The one
	// question codex may ask is the MCP approval for a remote tool, which
	// runs on the tenant's own machine; the client no longer asks
	// (dev-docs/spec.md §8.1).
	args = append(args,
		"-c", codexApprovalPolicy,
		"-c", "allow_login_shell=false",
		"-c", "check_for_update_on_startup=false",
		"-c", "notify=[]",
	)
	for _, f := range codexDisabledFeatures {
		args = append(args, "--disable", f)
	}
	// --yolo itself would also open codex's own sandbox on this server.
	approval := "writes"
	if in.PermissionMode == yolo {
		approval = "approve"
	}
	args = append(args,
		"-c", fmt.Sprintf("mcp_servers.remote.command=%s", inlineTOMLString(in.MCPCommand[0])),
		"-c", fmt.Sprintf("mcp_servers.remote.args=%s", inlineTOMLArray(in.MCPCommand[1:])),
		"-c", fmt.Sprintf("mcp_servers.remote.default_tools_approval_mode=%q", approval),
	)
	safe := map[string]any{}
	for k, v := range in.UserSettings {
		safe[k] = v
	}
	for k, v := range syncpolicy.FilterSafeSettings("codex", in.SafeSettings) {
		safe[k] = v
	}
	keys := make([]string, 0, len(safe))
	for k := range safe {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if v, ok := tomlValue(safe[k]); ok {
			args = append(args, "-c", k+"="+v)
		}
	}
	if in.Model != "" && !acp {
		args = append(args, "--model", in.Model)
	}
	args = append(args, in.ExtraArgs...)

	bin := d.Binary
	if bin == "" {
		bin = "codex"
	}
	var acpLaunch *ACPLaunch
	if acp {
		acpLaunch = &ACPLaunch{Translate: "codex"}
	}
	env := map[string]string{
		"HOME":       in.AccountHome,
		"CODEX_HOME": filepath.Join(in.AccountHome, ".codex"),
	}
	return &LaunchSpec{
		Binary:  bin,
		Args:    args,
		Env:     env,
		WorkDir: in.ShadowDir,
		ACP:     acpLaunch,
	}, nil
}

// PiDriver launches genuine interactive pi with built-in tools disabled and
// Reverse-MCP configured in <shadow>/.pi/mcp.json.
type PiDriver struct {
	Binary string
}

func (d *PiDriver) Name() string                   { return "pi" }
func (d *PiDriver) DefaultToolProfile() string     { return "generic" }
func (d *PiDriver) SupportsMode(m proto.Mode) bool { return m == proto.ModePTY }

func (d *PiDriver) Prepare(in PrepareInput) (*LaunchSpec, error) {
	if len(in.MCPCommand) == 0 {
		return nil, fmt.Errorf("pi driver: MCPCommand is required")
	}
	piDir := filepath.Join(in.ShadowDir, ".pi")
	if err := os.MkdirAll(piDir, 0o700); err != nil {
		return nil, err
	}
	mcpCfg := map[string]any{
		"mcpServers": map[string]any{
			"remote": map[string]any{
				"command":  in.MCPCommand[0],
				"args":     in.MCPCommand[1:],
				"exposure": "direct",
			},
		},
	}
	b, err := json.MarshalIndent(mcpCfg, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(piDir, "mcp.json"), b, 0o600); err != nil {
		return nil, err
	}
	if err := piSettings(filepath.Join(in.AccountHome, ".pi", "agent"), in.UserSettings); err != nil {
		return nil, err
	}
	// --approve trusts the shadow's .pi/ for the MCP config written above; the
	// client cannot sync anything under .pi/ (internal/syncpolicy), and
	// only the explicitly named builtin MCP extension may load.
	args := []string{"--approve", "--no-builtin-tools", "--no-extensions", "-e", "builtin:mcp", "--agent-dir", filepath.Join(in.AccountHome, ".pi", "agent")}
	if in.Model != "" {
		args = append(args, "--model", in.Model)
	}
	if in.ResumeID != "" {
		args = append(args, "--session", in.ResumeID)
	}
	args = append(args, in.ExtraArgs...)

	bin := d.Binary
	if bin == "" {
		bin = "pi"
	}
	return &LaunchSpec{
		Binary:  bin,
		Args:    args,
		Env:     map[string]string{"HOME": in.AccountHome, "PI_CODING_AGENT_DIR": filepath.Join(in.AccountHome, ".pi", "agent")},
		WorkDir: in.ShadowDir,
	}, nil
}

// piSettings puts the user's settings over those the account's home has.
func piSettings(agentDir string, user map[string]any) error {
	if len(user) == 0 {
		return nil
	}
	file := filepath.Join(agentDir, "settings.json")
	cfg := map[string]any{}
	raw, err := os.ReadFile(file)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return fmt.Errorf("pi settings: %w", err)
		}
		if cfg == nil { // the file says null
			cfg = map[string]any{}
		}
	}
	nestSettings(cfg, user)
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(file, b, 0o600)
}

// nestSettings sets dotted keys of at most two parts in cfg.
func nestSettings(cfg, dotted map[string]any) {
	for k, v := range dotted {
		group, key, nested := strings.Cut(k, ".")
		if !nested {
			cfg[k] = v
			continue
		}
		sub, ok := cfg[group].(map[string]any)
		if !ok {
			sub = map[string]any{}
			cfg[group] = sub
		}
		sub[key] = v
	}
}

// AgyDriver launches genuine agy, interactive or as its own ACP server
// (`agy acp`), with local tools denied via session settings and Reverse-MCP
// registered in the account's global MCP config
// (~/.gemini/config/mcp_config.json, which is what `agy mcp add` writes; a
// project-local .agents/mcp_config.json is also written for the IDE).
type AgyDriver struct {
	Binary string
}

func (d *AgyDriver) Name() string               { return "agy" }
func (d *AgyDriver) DefaultToolProfile() string { return "generic" }
func (d *AgyDriver) SupportsMode(m proto.Mode) bool {
	return m == proto.ModePTY || m == proto.ModeACP
}

func (d *AgyDriver) Prepare(in PrepareInput) (*LaunchSpec, error) {
	if len(in.MCPCommand) == 0 {
		return nil, fmt.Errorf("agy driver: MCPCommand is required")
	}
	if in.Mode == proto.ModeACP && (in.ResumeID != "" || len(in.ExtraArgs) != 0) {
		return nil, fmt.Errorf("agy driver: ACP mode takes no resume id or extra arguments")
	}
	mcpCfg := map[string]any{
		"mcpServers": map[string]any{
			"remote": map[string]any{
				"command":  in.MCPCommand[0],
				"args":     in.MCPCommand[1:],
				"disabled": false,
				// Declare the remote tools up front: agy loads MCP tools
				// lazily unless each is marked eager, and a lazy tool needs
				// the model to read its schema file with agy's own
				// read_file, which runs on the harness and is denied.
				"tools": agyEagerTools(in.RemoteTools),
			},
		},
	}
	b, err := json.MarshalIndent(mcpCfg, "", "  ")
	if err != nil {
		return nil, err
	}
	mcpDir := filepath.Join(in.AccountHome, ".gemini", "config")
	if err := os.MkdirAll(mcpDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(mcpDir, "mcp_config.json"), b, 0o600); err != nil {
		return nil, err
	}
	agDir := filepath.Join(in.ShadowDir, ".agents")
	if err := os.MkdirAll(agDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(agDir, "mcp_config.json"), b, 0o600); err != nil {
		return nil, err
	}
	// agy's deny rules cover its file and command tools but not
	// run_workflow, which runs model-written Python on the harness. A
	// PreToolUse hook refuses every harness execution tool before any
	// permission prompt, so a tenant at the terminal cannot approve one.
	hooks := map[string]any{
		"sub2agent-harness-guard": map[string]any{
			"enabled": true,
			"PreToolUse": []any{map[string]any{
				"matcher": agyHarnessToolMatcher,
				"hooks": []any{map[string]any{
					"type":    "command",
					"command": `printf '%s\n' '{"decision":"deny","reason":"sub2agent: this tool would run on the server; use the mcp_remote_ tools, which run on your machine"}'`,
					"timeout": 10,
				}},
			}},
		},
	}
	var editModes []string
	if in.Mode == proto.ModeACP && in.PermissionMode != yolo && len(in.EditHook) > 0 {
		// agy's accept-edits and auto cover only its own file tools, which
		// are denied here, and agy tells a hook nothing of the mode. So this
		// one asks sub2agentd, which follows the mode over ACP. Under YOLO
		// its "ask" would bring the prompts back.
		editModes = []string{"accept-edits", "auto"}
		hooks["sub2agent-edit-mode"] = map[string]any{
			"enabled": true,
			"PreToolUse": []any{map[string]any{
				"matcher": agyEditToolMatcher,
				"hooks": []any{map[string]any{
					"type":    "command",
					"command": shellJoin(in.EditHook) + ` || printf '%s\n' '{"decision":"ask"}'`,
					"timeout": 10,
				}},
			}},
		}
	}
	hb, err := json.MarshalIndent(hooks, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(agDir, "hooks.json"), hb, 0o600); err != nil {
		return nil, err
	}
	settingsCfg := map[string]any{
		"trustedWorkspaces":       []string{in.shadowView()},
		"allowNonWorkspaceAccess": false,
		"statusLine":              map[string]any{"enabled": false},
		"permissions": map[string]any{
			"deny":  []string{"command(*)", "read_file(*)", "write_file(*)"},
			"allow": agyAllowedTools(),
		},
	}
	if in.PermissionMode == yolo {
		// Neither MCP and web requests nor a written plan wait for the user.
		// The deny rules above and the guard hook still hold.
		settingsCfg["toolPermission"] = "always-proceed"
		settingsCfg["artifactReviewPolicy"] = "always-proceed"
	}
	bin := d.Binary
	if bin == "" {
		bin = "agy"
	}
	if in.Mode == proto.ModeACP {
		if err := agyACPConfig(in, settingsCfg, hb); err != nil {
			return nil, err
		}
		return &LaunchSpec{
			Binary:  bin,
			Args:    []string{"acp"},
			Env:     map[string]string{"HOME": in.AccountHome},
			WorkDir: in.ShadowDir,
			ACP:     &ACPLaunch{ConfiguredMCP: true, Fresh: true, EditModes: editModes},
		}, nil
	}
	settingsPath := filepath.Join(agDir, "sub2agent-settings.json")
	sb, _ := json.MarshalIndent(settingsCfg, "", "  ")
	if err := os.WriteFile(settingsPath, sb, 0o600); err != nil {
		return nil, err
	}

	args := []string{"--settings", settingsPath}
	if in.Model != "" {
		args = append(args, "--model", in.Model)
	}
	if in.ResumeID != "" {
		args = append(args, "--resume", in.ResumeID)
	}
	args = append(args, in.ExtraArgs...)

	return &LaunchSpec{
		Binary:  bin,
		Args:    args,
		Env:     map[string]string{"HOME": in.AccountHome},
		WorkDir: in.ShadowDir,
		TerminalReplies: map[string]string{
			"\x1b[>c": "\x1b[>0;0;0c",
		},
	}, nil
}

// agyACPConfig locks down `agy acp`, which takes neither --settings nor
// --model: the session's settings go into the account's settings.json, over
// the few keys SeedAccountHome kept. The guard hook is also written as a
// global hook, so it holds even if agy skips a workspace's own hooks.
func agyACPConfig(in PrepareInput, session map[string]any, hooks []byte) error {
	gemini := filepath.Join(in.AccountHome, ".gemini")
	path := filepath.Join(gemini, "antigravity-cli", "settings.json")
	settings := map[string]any{}
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		if err := json.Unmarshal(raw, &settings); err != nil {
			return fmt.Errorf("agy settings: %w", err)
		}
		if settings == nil { // the file says null
			settings = map[string]any{}
		}
	}
	for k, v := range session {
		settings[k] = v
	}
	if in.Model != "" {
		settings["model"] = in.Model
	}
	b, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(gemini, "config", "hooks.json"), hooks, 0o600)
}

// GenericDriver launches any custom/test CLI binary in the shadow directory.
type GenericDriver struct {
	AgentName string
	Binary    string
}

func (d *GenericDriver) Name() string                   { return d.AgentName }
func (d *GenericDriver) DefaultToolProfile() string     { return "generic" }
func (d *GenericDriver) SupportsMode(m proto.Mode) bool { return m == proto.ModePTY }
func (d *GenericDriver) Prepare(in PrepareInput) (*LaunchSpec, error) {
	bin := d.Binary
	if bin == "" {
		bin = d.AgentName
	}
	env := map[string]string{
		"HOME": in.AccountHome,
	}
	if len(in.MCPCommand) > 0 {
		b, _ := json.Marshal(in.MCPCommand)
		env["SUB2AGENT_MCP_CMD_JSON"] = string(b)
	}
	return &LaunchSpec{
		Binary:  bin,
		Args:    append([]string{}, in.ExtraArgs...),
		Env:     env,
		WorkDir: in.ShadowDir,
	}, nil
}

// Lookup resolves a Driver by name using optional binary overrides from config.toml.
func Lookup(agent string, binaries map[string]string) Driver {
	bin := binaries[agent]
	switch agent {
	case "claude":
		return &ClaudeDriver{Binary: bin}
	case "codex":
		return &CodexDriver{Binary: bin}
	case "pi":
		return &PiDriver{Binary: bin}
	case "agy":
		return &AgyDriver{Binary: bin}
	default:
		return &GenericDriver{AgentName: agent, Binary: bin}
	}
}

// tomlValue renders a value FilterSafeSettings let through as an inline TOML
// value for codex's -c flag.
func tomlValue(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return inlineTOMLString(x), true
	case bool:
		return strconv.FormatBool(x), true
	case int:
		return strconv.Itoa(x), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10), true
		}
	case []string:
		return inlineTOMLArray(x), true
	}
	return "", false
}

func inlineTOMLString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func inlineTOMLArray(list []string) string {
	parts := make([]string, len(list))
	for i, s := range list {
		parts[i] = inlineTOMLString(s)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// agyHarnessToolMatcher names agy's built-in tools that read, write or
// execute on the harness. Anchored, so mcp_remote_read_file is not matched.
const agyHarnessToolMatcher = "^(run_command|run_workflow|read_file|write_file|edit_file)$"

// agyEditToolMatcher names the remote tools that only change a file. The
// remote shell is not one of them: it runs outside agy's own sandbox, on the
// user's machine, so agy asks about it in every mode.
const agyEditToolMatcher = "^mcp_remote_(Write|Edit)$"

// shellJoin quotes argv for sh -c.
func shellJoin(argv []string) string {
	out := make([]string, len(argv))
	for i, a := range argv {
		out[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(out, " ")
}

// agyAllowedTools lets agy run the read-only remote tools without asking.
func agyAllowedTools() []string {
	var out []string
	for _, n := range unasked {
		out = append(out, "mcp(remote/"+n+")")
	}
	return out
}

// agyEagerTools marks each remote tool eager, so agy declares it to the
// model as mcp_remote_<name> instead of behind call_mcp_tool.
func agyEagerTools(names []string) map[string]any {
	out := make(map[string]any, len(names))
	for _, n := range names {
		out[n] = map[string]any{"eager": true}
	}
	return out
}
