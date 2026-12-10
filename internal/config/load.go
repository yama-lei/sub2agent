package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// DefaultClientPath returns ~/.config/sub2agent/config.toml (respecting XDG_CONFIG_HOME).
func DefaultClientPath() string {
	if v := os.Getenv("SUB2AGENT_CONFIG"); v != "" {
		return v
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "sub2agent", "config.toml")
	}
	home, _ := os.UserHomeDir()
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
			Profile:        "auto",
			BridgeLocalMCP: true,
		},
		Project: ProjectConfig{
			SyncInstructions: true,
			SyncSkills:       true,
			SyncSafeSettings: true,
			RunLocalHooks:    true,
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
	cfg := DefaultClient()
	if path != "" {
		if _, err := os.Stat(path); err == nil {
			if err := decodeClient(path, &cfg); err != nil {
				return cfg, err
			}
		} else if !os.IsNotExist(err) {
			return cfg, err
		}
	}
	if v := os.Getenv("SUB2AGENT_SERVER"); v != "" {
		cfg.Server = v
	}
	if v := os.Getenv("SUB2AGENT_TOKEN"); v != "" {
		cfg.Token = v
	}
	switch cfg.Terminal.Predict {
	case PredictAdaptive, PredictAlways, PredictNever:
	default:
		return cfg, fmt.Errorf("client config %s: terminal.predict = %q, want \"adaptive\", \"always\" or \"never\"", path, cfg.Terminal.Predict)
	}
	return cfg, nil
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
	cfg := DefaultClient()
	if _, err := os.Stat(path); err == nil {
		if err := decodeClient(path, &cfg); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	change(&cfg)
	return WriteDefaultClient(path, cfg)
}

// decodeClient reads a client config file over cfg and checks the policy:
// an unknown shell setting is an error, never a silent default. The keys of
// the retired approval prompt are dropped, so they are not written back.
func decodeClient(path string, cfg *ClientConfig) error {
	if err := decodeStrict(path, cfg); err != nil {
		return fmt.Errorf("decode client config %s: %w", path, err)
	}
	switch cfg.Policy.Shell {
	case ShellAllow, ShellDeny:
	default:
		return fmt.Errorf("client config %s: [policy] shell = %q: want %q or %q", path, cfg.Policy.Shell, ShellAllow, ShellDeny)
	}
	cfg.Policy.Mode, cfg.Policy.AcceptEditsInCwd, cfg.Policy.AllowPrefixes = "", false, nil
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
	return cfg, nil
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

// decodeStrict decodes a TOML file and rejects keys the config does not
// define: a misspelt security setting must not silently fall back to its
// default.
func decodeStrict(path string, v any) error {
	md, err := toml.DecodeFile(path, v)
	if err != nil {
		return err
	}
	if und := md.Undecoded(); len(und) > 0 {
		keys := make([]string, len(und))
		for i, k := range und {
			keys[i] = k.String()
		}
		return fmt.Errorf("unknown key(s): %s", strings.Join(keys, ", "))
	}
	return nil
}
