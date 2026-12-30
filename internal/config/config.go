// Package config defines the unified config.toml schemas for both the client
// (sub / sub2agent) and the server (sub2agentd).
//
// Server config.toml holds static deployment/runtime configuration only.
// Users, hashed API keys, encrypted upstream accounts, cooldowns, and usage
// logs live in the database configured under [database].
package config

// ClientConfig maps ~/.config/sub2agent/config.toml (mode 0600).
// Token may also be supplied via SUB2AGENT_TOKEN instead of the file.
type ClientConfig struct {
	Server       string           `toml:"server"`
	Token        string           `toml:"token"`
	DefaultAgent string           `toml:"default_agent"`
	DefaultMode  string           `toml:"default_mode"` // "pty" | "acp"
	Policy       PolicyConfig     `toml:"policy"`
	Tools        ToolsConfig      `toml:"tools"`
	Project      ProjectConfig    `toml:"project"`
	Transcript   TranscriptConfig `toml:"transcript"`
	Terminal     TerminalConfig   `toml:"terminal"`
	// Local configures the agents Local Host runs on this machine
	// (dev-docs/spec.md §13.2).
	Local LocalConfig `toml:"local,omitempty"`
	// Keepalive is how often sub pings the server; a connection silent for
	// three intervals is taken as dead and reconnected. Default "20s".
	Keepalive string `toml:"keepalive"`
	// TUI holds the Rust client's settings (dev-docs/plan-tui.md §7 T5).
	// Preserve this table when a Go test peer updates the shared format.
	TUI map[string]any `toml:"tui,omitempty"`
}

// PolicyConfig is the client's local gate (dev-docs/spec.md §8.1). It asks
// nobody: the harness asks before a tool writes or runs anything, and these
// rules hold whatever the server sends.
type PolicyConfig struct {
	// Shell is ShellAllow (default) or ShellDeny, which refuses every
	// shell command the agent sends.
	Shell     string   `toml:"shell"`
	DenyPaths []string `toml:"deny_paths"`
	AddDirs   []string `toml:"add_dirs"`

	// Deprecated: ignored. Accepted so config files written before the
	// harness took over approvals still load; never written back.
	Mode             string   `toml:"mode,omitempty"`
	AcceptEditsInCwd bool     `toml:"accept_edits_in_cwd,omitempty"`
	AllowPrefixes    []string `toml:"allow_prefixes,omitempty"`
}

const (
	ShellAllow = "allow"
	ShellDeny  = "deny"
)

type ToolsConfig struct {
	Profile string `toml:"profile"` // "auto"|"claude"|"codex"|"gemini"|"pi"|"generic"

	// Deprecated: ignored, no client ever ran project MCP servers. Accepted
	// so older config files still load; never written back.
	BridgeLocalMCP bool `toml:"bridge_local_mcp,omitempty"`
}

type ProjectConfig struct {
	SyncInstructions bool `toml:"sync_instructions"`
	SyncSkills       bool `toml:"sync_skills"`
	SyncSafeSettings bool `toml:"sync_safe_settings"`

	// Deprecated: ignored, no client ever ran project hooks. As above.
	RunLocalHooks bool `toml:"run_local_hooks,omitempty"`
}

type TranscriptConfig struct {
	MirrorLocal      bool `toml:"mirror_local"`
	RewriteToolNames bool `toml:"rewrite_tool_names"`
	// Key is the transcript key `sub login` derives from the portal
	// password (base64); empty: no cloud sync (dev-docs/spec.md §7.2).
	Key string `toml:"key,omitempty"`
}

// ServerTranscriptConfig tunes transcript cloud sync (dev-docs/spec.md §7).
type ServerTranscriptConfig struct {
	// MountRecent is how many of a project's most recent sessions are
	// placed in the sandbox at start. Default 50.
	MountRecent int `toml:"mount_recent"`
}

// TerminalConfig tunes the local PTY terminal.
type TerminalConfig struct {
	// Predict is local echo prediction ("mosh mode"): "adaptive" draws
	// predicted keystrokes only while the echo round trip is slow,
	// "always" draws them from the first confirmed one, "never" passes
	// the remote PTY through untouched.
	Predict string `toml:"predict"`
}

// LocalConfig lists local agents. An entry whose id names a built-in agent
// (claude, codex) replaces it; other ids add an agent.
type LocalConfig struct {
	Agents []LocalAgent `toml:"agents,omitempty"`
}

// LocalAgent is one ACP agent Local Host starts as the user, with the
// user's own login and configuration.
type LocalAgent struct {
	ID   string `toml:"id"`
	Name string `toml:"name,omitempty"`
	// Command is the program and its arguments; it speaks ACP on stdio,
	// or codex's app-server protocol when Translate is "codex".
	Command   []string          `toml:"command,omitempty"`
	Env       map[string]string `toml:"env,omitempty"`
	Translate string            `toml:"translate,omitempty"`
	// Prompt names the prompt content the agent accepts beyond text:
	// "image", "audio", "embedded_context".
	Prompt   []string `toml:"prompt,omitempty"`
	Disabled bool     `toml:"disabled,omitempty"`
}

// Predict modes for TerminalConfig.Predict.
const (
	PredictAdaptive = "adaptive"
	PredictAlways   = "always"
	PredictNever    = "never"
)

// ServerConfig maps sub2agentd's static config.toml.
type ServerConfig struct {
	Listen        string `toml:"listen"`
	DataDir       string `toml:"data_dir"`
	IdleHibernate string `toml:"idle_hibernate"`
	// OfflineCancel is how long an ACP agent goes on without its client
	// before the turn is cancelled. Default "2m".
	OfflineCancel string `toml:"offline_cancel"`
	SpoolBytes    int    `toml:"spool_bytes"`
	// Keepalive is how often the gateway pings an attached client; a client
	// silent for three intervals is detached (the session lingers). Default "20s".
	Keepalive string            `toml:"keepalive"`
	Database  DatabaseConfig    `toml:"database"`
	Security  SecurityConfig    `toml:"security"`
	Admin     AdminConfig       `toml:"admin"`
	Sandbox   SandboxConfig     `toml:"sandbox"`
	Binaries  map[string]string `toml:"binaries"`
	// Transcript tunes transcript cloud sync.
	Transcript ServerTranscriptConfig `toml:"transcript"`
	// ACPBinaries are the ACP servers for mode "acp" by agent, where the
	// agent's own binary does not speak ACP (claude: claude-agent-acp).
	ACPBinaries map[string]string `toml:"acp_binaries"`
	// ClientDir holds client binaries named sub2agent-OS-ARCH[.exe];
	// when set they are served with install scripts (/install.sh,
	// /install.ps1, /download/...). Empty: no downloads.
	ClientDir string `toml:"client_dir"`
	// PublicURL is the address clients reach this server at, e.g.
	// https://sub2agent.example.com, for the commands the portal and
	// install scripts give out. Empty: the address each request came in at.
	PublicURL string `toml:"public_url"`
	// QuotaAfterUse reads a claude or agy account's quota with its own CLI
	// after a session used it, at most once per this interval per account
	// (codex sessions report theirs as they run). Default "10m"; "off"
	// reads only when an admin asks (POST /v1/quota/refresh).
	QuotaAfterUse string `toml:"quota_after_use"`
	// Workspace configures cloud workspaces in the portal.
	Workspace WorkspaceConfig `toml:"workspace"`
	// MCP configures the public endpoint for external agents.
	MCP MCPConfig `toml:"mcp"`
	// GitHub configures the portal's GitHub integration.
	GitHub GitHubConfig `toml:"github"`
}

// MCPConfig configures <public_url>/mcp, where external agents use what a
// user allowed them: agent sessions and machines.
type MCPConfig struct {
	Enabled bool `toml:"enabled"`
}

// WorkspaceConfig configures cloud workspaces: server-side checkouts the
// portal runs agents in.
type WorkspaceConfig struct {
	Enabled bool `toml:"enabled"`
	// ClientBin is the Linux sub2agent client that runs tools inside a
	// workspace. Empty: sub2agent-linux-<arch> from client_dir.
	ClientBin string `toml:"client_bin"`
	// MaxRunning limits each user's concurrently running agents. Default 4.
	MaxRunning int `toml:"max_running"`
	// IdleTimeout stops an idle agent process (the workspace is kept).
	// Default "10m".
	IdleTimeout string `toml:"idle_timeout"`
	// TrustedHosts replaces the built-in package-registry list of the
	// "trusted" network level.
	TrustedHosts []string `toml:"trusted_hosts"`
}

// GitHubConfig configures the GitHub integration.
type GitHubConfig struct {
	APIURL string `toml:"api_url"` // default https://api.github.com
	WebURL string `toml:"web_url"` // default https://github.com
	// ClientID of an OAuth app with device flow enabled; empty: users paste
	// a personal access token.
	ClientID string `toml:"client_id"`
	// WebhookSecret enables POST /webhooks/github. The environment variable
	// SUB2AGENTD_GITHUB_WEBHOOK_SECRET overrides it.
	WebhookSecret string `toml:"webhook_secret"`
}

type DatabaseConfig struct {
	Driver string `toml:"driver"` // "sqlite" (default) | "postgres"
	DSN    string `toml:"dsn"`
}

type SecurityConfig struct {
	// MasterKeyFile points to a 0600 keyfile used when SUB2AGENTD_MASTER_KEY is unset.
	MasterKeyFile string `toml:"master_key_file"`
}

type AdminConfig struct {
	Listen string `toml:"listen"` // loopback-only by default, e.g. "127.0.0.1:8444"
}

type SandboxConfig struct {
	Engine          string `toml:"engine"` // "bwrap" | "none"
	BwrapPath       string `toml:"bwrap_path"`
	BlockPrivateNet bool   `toml:"block_private_net"`
	// Home is the HOME every sandboxed CLI sees; its cwd is <home>/<project>.
	// The same for every session, so an account looks like one machine.
	// Default "/home/dev".
	Home string `toml:"home"`
}
