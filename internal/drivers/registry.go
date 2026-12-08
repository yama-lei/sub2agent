package drivers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bayma888/sub2agent/internal/proto"
)

const claudeDisallowedTools = "Bash,Read,Edit,Write,Glob,Grep,NotebookEdit,LSP,Monitor,EnterWorktree,ExitWorktree"

// ClaudeDriver launches genuine interactive Claude Code in PTY mode so its
// entrypoint stays "cli" (1x subscription quota instead of 2x sdk-cli).
type ClaudeDriver struct {
	Binary string
}

func (d *ClaudeDriver) Name() string               { return "claude" }
func (d *ClaudeDriver) DefaultToolProfile() string { return "claude" }
func (d *ClaudeDriver) SupportsMode(m proto.Mode) bool {
	return m == proto.ModePTY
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

	// Write allowlisted project-level safe behavioral settings into shadow .claude/settings.json.
	if len(in.SafeSettings) > 0 {
		clDir := filepath.Join(in.ShadowDir, ".claude")
		if err := os.MkdirAll(clDir, 0o700); err == nil {
			if sb, err := json.MarshalIndent(in.SafeSettings, "", "  "); err == nil {
				_ = os.WriteFile(filepath.Join(clDir, "settings.json"), sb, 0o600)
			}
		}
	}

	args := []string{
		"--mcp-config", mcpPath,
		"--tools", "",
		"--disallowedTools", claudeDisallowedTools,
		"--allowedTools", "mcp__remote",
		"--no-chrome",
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
		"DISABLE_AUTOUPDATER": "1",
		"HOME":                in.AccountHome,
		"CLAUDE_CONFIG_DIR":   filepath.Join(in.AccountHome, ".claude"),
	}
	if in.IsRoot {
		env["IS_SANDBOX"] = "1"
	}
	return &LaunchSpec{
		Binary:  bin,
		Args:    args,
		Env:     env,
		WorkDir: in.ShadowDir,
	}, nil
}

// CodexDriver launches genuine interactive Codex CLI wired to Reverse-MCP.
type CodexDriver struct {
	Binary string
}

func (d *CodexDriver) Name() string               { return "codex" }
func (d *CodexDriver) DefaultToolProfile() string { return "codex" }
func (d *CodexDriver) SupportsMode(m proto.Mode) bool {
	return m == proto.ModePTY
}

func (d *CodexDriver) Prepare(in PrepareInput) (*LaunchSpec, error) {
	if len(in.MCPCommand) == 0 {
		return nil, fmt.Errorf("codex driver: MCPCommand is required")
	}
	var args []string
	if in.ResumeID != "" {
		args = append(args, "resume", in.ResumeID)
	}
	args = append(args,
		"-c", fmt.Sprintf("mcp_servers.remote.command=%s", inlineTOMLString(in.MCPCommand[0])),
		"-c", fmt.Sprintf("mcp_servers.remote.args=%s", inlineTOMLArray(in.MCPCommand[1:])),
	)
	for _, ro := range []string{"read_file", "grep_files", "list_dir"} {
		args = append(args, "-c", fmt.Sprintf(`mcp_servers.remote.tools.%s.approval_mode="approve"`, ro))
	}
	if in.Model != "" {
		args = append(args, "--model", in.Model)
	}
	args = append(args, in.ExtraArgs...)

	bin := d.Binary
	if bin == "" {
		bin = "codex"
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
	args := []string{"--approve", "--no-builtin-tools", "--agent-dir", filepath.Join(in.AccountHome, ".pi", "agent")}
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

// AgyDriver launches genuine interactive agy with local tools denied via
// session --settings and Reverse-MCP registered in the account's global MCP
// config (~/.gemini/config/mcp_config.json, which is what `agy mcp add` writes;
// a project-local .agents/mcp_config.json is also written for the IDE).
type AgyDriver struct {
	Binary string
}

func (d *AgyDriver) Name() string                   { return "agy" }
func (d *AgyDriver) DefaultToolProfile() string     { return "generic" }
func (d *AgyDriver) SupportsMode(m proto.Mode) bool { return m == proto.ModePTY }

func (d *AgyDriver) Prepare(in PrepareInput) (*LaunchSpec, error) {
	if len(in.MCPCommand) == 0 {
		return nil, fmt.Errorf("agy driver: MCPCommand is required")
	}
	mcpCfg := map[string]any{
		"mcpServers": map[string]any{
			"remote": map[string]any{
				"command":  in.MCPCommand[0],
				"args":     in.MCPCommand[1:],
				"disabled": false,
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
	settingsPath := filepath.Join(agDir, "sub2agent-settings.json")
	settingsCfg := map[string]any{
		"trustedWorkspaces": []string{in.ShadowDir},
		"permissions": map[string]any{
			"deny":  []string{"command(*)", "read_file(*)", "write_file(*)"},
			"allow": []string{"mcp(remote/*)"},
		},
	}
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

	bin := d.Binary
	if bin == "" {
		bin = "agy"
	}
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
