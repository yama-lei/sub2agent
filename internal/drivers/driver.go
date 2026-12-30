// Package drivers abstracts server-side real CLI harnesses (claude, codex,
// gemini, opencode, pi, agy).
package drivers

import "github.com/yama-lei/sub2agent/internal/proto"

// LaunchSpec describes how to spawn a real CLI inside a session sandbox.
type LaunchSpec struct {
	Binary  string
	Args    []string
	Env     map[string]string
	WorkDir string
	// TerminalReplies are extra terminal probe answers required before the CLI
	// draws (e.g. agy 1.5.17 waits for secondary device attributes ESC[>c).
	TerminalReplies map[string]string
	// ACP is set for mode "acp": the process speaks ACP (or, with Translate,
	// another JSON-RPC protocol) on stdin/stdout instead of drawing a TUI.
	ACP *ACPLaunch
}

// ACPLaunch is how the server talks to an agent started for mode "acp".
type ACPLaunch struct {
	// SessionMeta replaces _meta on every session-creating ACP request.
	SessionMeta map[string]any
	// Translate names the bridge between ACP and the process's own protocol
	// ("codex": app-server JSON-RPC). Empty: the process speaks ACP.
	Translate string
	// ConfiguredMCP: the driver already wrote the Reverse-MCP server into the
	// agent's own config, so sessions are opened with no MCP servers.
	ConfiguredMCP bool
	// Fresh: the sandbox starts without earlier sessions and with the leased
	// account signed in, so the agent's offers to load, resume or list
	// sessions and to sign in are withdrawn.
	Fresh bool
	// EditModes are the permission modes in which the agent changes files
	// without asking. The edit hook follows them.
	EditModes []string
}

// PrepareInput supplies everything a Driver needs to configure a shadow dir.
type PrepareInput struct {
	ShadowDir string
	// ShadowView is where the CLI sees ShadowDir inside the sandbox, for
	// paths written into files (args, env and workdir are remapped by the
	// sandbox). Empty: ShadowDir.
	ShadowView  string
	AccountHome string
	MCPCommand  []string // e.g. [sub2agentd, "_mcp-shim", callbackFile, toolsFile, listedFile]
	// EditHook, when set, is a command that says whether a remote tool may
	// change a file unasked in the session's current permission mode.
	EditHook []string // e.g. [sub2agentd, "_edit-hook", callbackFile]
	// RemoteTools names the client tools the remote MCP server offers at
	// launch, so a driver can declare them up front.
	RemoteTools  []string
	Model        string
	ResumeID     string
	Mode         proto.Mode
	SafeSettings map[string]any // allowlisted project-level behavioral settings
	// UserSettings are the user's own settings by dotted key, checked by
	// package userhome. Project settings outrank them.
	UserSettings map[string]any
	// PermissionMode is the mode the user has the agent start in: "" as the
	// harness does by itself, "yolo", or a mode of Claude Code.
	PermissionMode string
	ExtraArgs      []string
	IsRoot         bool
}

func (in PrepareInput) shadowView() string {
	if in.ShadowView != "" {
		return in.ShadowView
	}
	return in.ShadowDir
}

// Driver adapts one official coding CLI to sub2agentd's server runtime.
type Driver interface {
	Name() string
	DefaultToolProfile() string
	SupportsMode(mode proto.Mode) bool
	Prepare(in PrepareInput) (*LaunchSpec, error)
}
