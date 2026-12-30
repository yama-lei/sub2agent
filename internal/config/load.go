package config

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// ErrNoPath is returned for an empty client config path.
var ErrNoPath = errors.New("no client config file: set HOME, or SUB2AGENT_CONFIG to its path")

// DefaultClientPath returns ~/.config/sub2agent/config.toml (respecting
// XDG_CONFIG_HOME). Without a home directory it returns "", which the readers
// and writers refuse: a path below the current directory could be a
// repository's own.
func DefaultClientPath() string {
	if v := os.Getenv("SUB2AGENT_CONFIG"); v != "" {
		return v
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "sub2agent", "config.toml")
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return ""
	}
	return filepath.Join(home, ".config", "sub2agent", "config.toml")
}

// DefaultServerPath returns SUB2AGENTD_CONFIG or ./config.toml.
func DefaultServerPath() string {
	if v := os.Getenv("SUB2AGENTD_CONFIG"); v != "" {
		return v
	}
	return "config.toml"
}

// DefaultClient returns a ClientConfig with safe defaults.
func DefaultClient() ClientConfig {
	return ClientConfig{
		Server:       "ws://127.0.0.1:8443/v1/session",
		DefaultAgent: "claude",
		DefaultMode:  "pty",
		Policy: PolicyConfig{
			Shell: ShellAllow,
			DenyPaths: []string{
				"~/.ssh",
				"~/.aws",
				"~/.gnupg",
				"~/.config/sub2agent",
			},
		},
		Tools: ToolsConfig{
			Profile: "auto",
		},
		Project: ProjectConfig{
			SyncInstructions: true,
			SyncSkills:       true,
			SyncSafeSettings: true,
		},
		Transcript: TranscriptConfig{
			MirrorLocal:      true,
			RewriteToolNames: true,
		},
		Terminal: TerminalConfig{Predict: PredictAdaptive},
	}
}

// LoadClient reads ClientConfig from path (applying defaults when fields are omitted
// or when path does not exist). SUB2AGENT_TOKEN and SUB2AGENT_SERVER override the file.
func LoadClient(path string) (ClientConfig, error) {
	cfg, err := ReadClientFile(path)
	if err != nil {
		return cfg, err
	}
	// Environment overrides must not carry a token to another endpoint,
	// or cloud sync to another sign-in.
	if v := os.Getenv("SUB2AGENT_SERVER"); v != "" && v != cfg.Server {
		cfg.Server = v
		cfg.Token = ""
		cfg.Transcript.Sync = false
	}
	if v := os.Getenv("SUB2AGENT_TOKEN"); v != "" && v != cfg.Token {
		cfg.Token = v
		cfg.Transcript.Sync = false
	}
	if err := ValidateClient(cfg); err != nil {
		return cfg, fmt.Errorf("client config %s: %w", path, err)
	}
	return cfg, nil
}

// ValidateClient checks the settings whose bad values must never be read
// as a default: the loader and every writer (UpdateClient, the launcher)
// use it, so a value that would not load is never written.
func ValidateClient(cfg ClientConfig) error {
	switch cfg.Policy.Shell {
	case ShellAllow, ShellDeny:
	default:
		return fmt.Errorf("[policy] shell = %q: want %q or %q", cfg.Policy.Shell, ShellAllow, ShellDeny)
	}
	for key, value := range cfg.TUI {
		switch {
		case strings.EqualFold(key, "theme"):
			switch value {
			case "dark", "light", "none":
			default:
				return errors.New(`tui.theme: want "dark", "light" or "none"`)
			}
		case strings.EqualFold(key, "notify"):
			if _, ok := value.(bool); !ok {
				return errors.New("tui.notify: want true or false")
			}
		}
	}
	switch cfg.Terminal.Predict {
	case PredictAdaptive, PredictAlways, PredictNever:
	default:
		return fmt.Errorf("terminal.predict = %q, want \"adaptive\", \"always\" or \"never\"", cfg.Terminal.Predict)
	}
	seen := map[string]bool{}
	for i, a := range cfg.Local.Agents {
		if !validAgentID(a.ID) {
			return fmt.Errorf("[[local.agents]] #%d: id %q: want letters, digits, '-' or '_'", i+1, a.ID)
		}
		if seen[a.ID] {
			return fmt.Errorf("[[local.agents]] id %q appears twice", a.ID)
		}
		seen[a.ID] = true
		if !a.Disabled && len(a.Command) == 0 {
			return fmt.Errorf("[[local.agents]] %s: command is empty", a.ID)
		}
		switch a.Translate {
		case "", "codex", "opencode":
		default:
			return fmt.Errorf("[[local.agents]] %s: translate = %q: want \"\", \"codex\" or \"opencode\"", a.ID, a.Translate)
		}
		for _, p := range a.Prompt {
			switch p {
			case "image", "audio", "embedded_context":
			default:
				return fmt.Errorf("[[local.agents]] %s: prompt %q: want image, audio or embedded_context", a.ID, p)
			}
		}
	}
	return nil
}

func validAgentID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// ValidKeepalive checks a keepalive setting before it is written: empty
// (the 20s default) or a positive Go duration such as "20s".
func ValidKeepalive(s string) error {
	if s == "" {
		return nil
	}
	if d, err := time.ParseDuration(s); err != nil || d <= 0 {
		return fmt.Errorf("keepalive = %q: want a positive duration such as \"20s\"", s)
	}
	return nil
}

// WriteDefaultClient writes a 0600 client config.toml, replacing any there.
func WriteDefaultClient(path string, cfg ClientConfig) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.toml")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := toml.NewEncoder(tmp).Encode(cfg); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// UpdateClient changes the client config at path with change and writes
// it back (0600), keeping every setting change leaves alone. With no file
// at path it starts from the defaults. SUB2AGENT_SERVER and
// SUB2AGENT_TOKEN are not read: what is written is what the file holds.
func UpdateClient(path string, change func(*ClientConfig)) error {
	cfg, err := ReadClientFile(path)
	if err != nil {
		return err
	}
	change(&cfg)
	if err := ValidateClient(cfg); err != nil {
		return fmt.Errorf("client config %s: %w", path, err)
	}
	return WriteDefaultClient(path, cfg)
}

// ReadClientFile reads the client config at path over the defaults, as
// UpdateClient does: SUB2AGENT_SERVER and SUB2AGENT_TOKEN are not applied,
// so it is what the file holds. No file at path: the defaults.
func ReadClientFile(path string) (ClientConfig, error) {
	cfg := DefaultClient()
	if path == "" {
		return cfg, ErrNoPath
	}
	if _, err := os.Stat(path); err == nil {
		if err := decodeClient(path, &cfg); err != nil {
			return cfg, err
		}
	} else if !os.IsNotExist(err) {
		return cfg, err
	}
	return cfg, nil
}

// decodeClient reads a client config file over cfg and checks the policy:
// an unknown shell setting is an error, never a silent default. The keys of
// the retired approval prompt are dropped, so they are not written back.
func decodeClient(path string, cfg *ClientConfig) error {
	if err := decodeStrict(path, cfg); err != nil {
		return fmt.Errorf("decode client config %s: %w", path, err)
	}
	if err := ValidateClient(*cfg); err != nil {
		return fmt.Errorf("client config %s: %w", path, err)
	}
	// The other config fields are normalized by their struct tags. Keep
	// the known map keys in the same canonical case as the Rust client.
	for key, value := range cfg.TUI {
		if strings.EqualFold(key, "theme") || strings.EqualFold(key, "notify") {
			delete(cfg.TUI, key)
			cfg.TUI[strings.ToLower(key)] = value
		}
	}
	cfg.Policy.Mode, cfg.Policy.AcceptEditsInCwd, cfg.Policy.AllowPrefixes = "", false, nil
	cfg.Tools.BridgeLocalMCP, cfg.Project.RunLocalHooks = false, false
	return nil
}

// DefaultServer returns a ServerConfig with safe defaults.
func DefaultServer() ServerConfig {
	dataDir := filepath.Join(os.TempDir(), "sub2agent-data")
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dataDir = filepath.Join(home, ".local", "share", "sub2agent")
	}
	return ServerConfig{
		Listen:        "127.0.0.1:8443",
		DataDir:       dataDir,
		IdleHibernate: "8m",
		OfflineCancel: "2m",
		SpoolBytes:    16 * 1024 * 1024,
		Database: DatabaseConfig{
			Driver: "sqlite",
			DSN:    filepath.Join(dataDir, "sub2agent.db"),
		},
		Security: SecurityConfig{
			MasterKeyFile: filepath.Join(dataDir, "master.key"),
		},
		Admin: AdminConfig{
			Listen: "127.0.0.1:8444",
		},
		Sandbox: SandboxConfig{
			Engine:          "bwrap",
			BwrapPath:       "/usr/bin/bwrap",
			BlockPrivateNet: true,
		},
		Binaries: map[string]string{
			"claude":   "claude",
			"codex":    "codex",
			"gemini":   "gemini",
			"opencode": "opencode",
			"pi":       "pi",
			"agy":      "agy",
		},
		ACPBinaries: map[string]string{
			"claude": "claude-agent-acp",
		},
	}
}

// LoadServer reads ServerConfig from path, applying defaults for unset fields.
func LoadServer(path string) (ServerConfig, error) {
	cfg := DefaultServer()
	if path != "" {
		if _, err := os.Stat(path); err == nil {
			if err := decodeStrict(path, &cfg); err != nil {
				return cfg, fmt.Errorf("decode server config %s: %w", path, err)
			}
		} else if !os.IsNotExist(err) {
			return cfg, err
		}
	}
	if cfg.DataDir != "" {
		if cfg.Database.DSN == "" {
			cfg.Database.DSN = filepath.Join(cfg.DataDir, "sub2agent.db")
		}
		if cfg.Security.MasterKeyFile == "" {
			cfg.Security.MasterKeyFile = filepath.Join(cfg.DataDir, "master.key")
		}
	}
	if cfg.SpoolBytes <= 0 {
		cfg.SpoolBytes = 16 * 1024 * 1024
	}
	if cfg.Transcript.MountRecent <= 0 {
		cfg.Transcript.MountRecent = 50
	}
	if cfg.Sandbox.Home == "" {
		cfg.Sandbox.Home = "/home/dev"
	}
	if v := os.Getenv("SUB2AGENTD_GITHUB_WEBHOOK_SECRET"); v != "" {
		cfg.GitHub.WebhookSecret = v
	}
	if v := cfg.OfflineCancel; v != "" {
		if d, err := time.ParseDuration(v); err != nil || d <= 0 {
			return cfg, fmt.Errorf("offline_cancel = %q: want a positive duration such as \"2m\"", v)
		}
	}
	if err := checkSandboxHome(cfg.Sandbox.Home); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// checkSandboxHome rejects a sandbox home the sandbox cannot bind on its
// own: it must be absolute and clean, and not the root, the tmpfs /tmp, or
// anything under the system dirs bound from the host.
func checkSandboxHome(h string) error {
	if !strings.HasPrefix(h, "/") || path.Clean(h) != h || h == "/" {
		return fmt.Errorf("sandbox.home = %q: want a clean absolute path other than /", h)
	}
	for _, sys := range []string{"/tmp", "/proc", "/dev", "/sys", "/etc", "/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32", "/run", "/var", "/opt", "/nix", "/snap"} {
		if h == sys || strings.HasPrefix(h, sys+"/") {
			return fmt.Errorf("sandbox.home = %q: must not be in %s", h, sys)
		}
	}
	return nil
}

// QuotaAfterUseInterval parses QuotaAfterUse: 0 for off, 10m by default.
func (c ServerConfig) QuotaAfterUseInterval() (time.Duration, error) {
	switch v := strings.TrimSpace(c.QuotaAfterUse); v {
	case "":
		return 10 * time.Minute, nil
	case "off", "0":
		return 0, nil
	default:
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Minute {
			return 0, fmt.Errorf("quota_after_use = %q: want a duration of 1m or more, or \"off\"", v)
		}
		return d, nil
	}
}

// KeepaliveInterval parses Keepalive, defaulting to 20s.
func (c ServerConfig) KeepaliveInterval() time.Duration { return keepalive(c.Keepalive) }

// KeepaliveInterval parses Keepalive, defaulting to 20s.
func (c ClientConfig) KeepaliveInterval() time.Duration { return keepalive(c.Keepalive) }

func keepalive(s string) time.Duration {
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return 20 * time.Second
}

// IdleDuration parses IdleHibernate, defaulting to 8m.
func (c ServerConfig) IdleDuration() time.Duration {
	if d, err := time.ParseDuration(c.IdleHibernate); err == nil && d > 0 {
		return d
	}
	return 8 * time.Minute
}

// OfflineCancelDuration parses OfflineCancel, defaulting to 2m.
func (c ServerConfig) OfflineCancelDuration() time.Duration {
	if d, err := time.ParseDuration(c.OfflineCancel); err == nil && d > 0 {
		return d
	}
	return 2 * time.Minute
}

// decodeStrict decodes a TOML file and rejects keys the config does not
// define: a misspelt security setting must not silently fall back to its
// default. It also rejects what the library would misread without an error.
// Keys below a kept table (the client's [tui], which Go only carries) are
// not checked: the library counts the nested ones as undecoded.
func decodeStrict(path string, v any) error {
	var raw map[string]any
	if _, err := toml.DecodeFile(path, &raw); err != nil {
		return err
	}
	if err := checkTable("", raw); err != nil {
		return err
	}
	_, client := v.(*ClientConfig)
	if client {
		for key, value := range raw {
			if _, ok := value.(map[string]any); strings.EqualFold(key, "tui") && !ok {
				return errors.New("tui: want a table")
			}
		}
	}
	md, err := toml.DecodeFile(path, v)
	if err != nil {
		return err
	}
	var keys []string
	for _, k := range md.Undecoded() {
		if !client || len(k) < 2 || !strings.EqualFold(k[0], "tui") {
			keys = append(keys, k.String())
		}
	}
	if len(keys) > 0 {
		return fmt.Errorf("unknown key(s): %s", strings.Join(keys, ", "))
	}
	return nil
}

// freeTables are the settings whose keys are the user's own names.
var freeTables = []string{"local.agents.env", "binaries", "acp_binaries"}

// checkTable rejects a key spelled in two ways, of which the library would
// pick one at random, and a free table that is not a table, which it would
// drop.
func checkTable(path string, table map[string]any) error {
	var seen []string
	for key, value := range table {
		for _, k := range seen {
			if strings.EqualFold(k, key) {
				return fmt.Errorf("%s is set twice, in different case", path+strings.ToLower(key))
			}
		}
		seen = append(seen, key)
		at := path + key
		free := false
		for _, f := range freeTables {
			free = free || strings.EqualFold(f, at)
		}
		switch v := value.(type) {
		case map[string]any:
			if !free {
				if err := checkTable(at+".", v); err != nil {
					return err
				}
			}
			continue
		case []map[string]any:
			if !free {
				for _, t := range v {
					if err := checkTable(at+".", t); err != nil {
						return err
					}
				}
				continue
			}
		case []any: // inline tables
			if !free {
				for _, item := range v {
					if t, ok := item.(map[string]any); ok {
						if err := checkTable(at+".", t); err != nil {
							return err
						}
					}
				}
			}
		}
		if free {
			return fmt.Errorf("%s: want a table of strings", at)
		}
	}
	return nil
}
