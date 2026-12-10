package launcher

import (
	"fmt"
	"strings"

	"github.com/yama-lei/sub2agent/internal/client"
	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
)

type fieldKind int

const (
	kindText   fieldKind = iota // edited in a text box
	kindSecret                  // edited in a masked box, shown masked
	kindList                    // comma-separated text
	kindBool                    // Enter toggles
	kindChoice                  // Enter and ←/→ cycle through choices
	kindLogin                   // Enter asks the portal password (transcript sync)
)

// field is one row of the Settings tab. get reads the value as text and
// set parses and checks it: set refusing a value means nothing is written.
type field struct {
	section string
	label   string
	help    string
	kind    fieldKind
	choices []string
	env     string // an environment variable that overrides the file value
	get     func(c *config.ClientConfig) string
	set     func(c *config.ClientConfig, v string) error
}

func boolField(section, label, help string, p func(c *config.ClientConfig) *bool) field {
	return field{
		section: section, label: label, help: help, kind: kindBool,
		get: func(c *config.ClientConfig) string { return fmt.Sprint(*p(c)) },
		set: func(c *config.ClientConfig, v string) error {
			switch v {
			case "true":
				*p(c) = true
			case "false":
				*p(c) = false
			default:
				return fmt.Errorf("%s: want true or false", label)
			}
			return nil
		},
	}
}

func choiceField(section, label, help string, choices []string, p func(c *config.ClientConfig) *string) field {
	return field{
		section: section, label: label, help: help, kind: kindChoice, choices: choices,
		get: func(c *config.ClientConfig) string { return *p(c) },
		set: func(c *config.ClientConfig, v string) error {
			for _, ok := range choices {
				if v == ok {
					*p(c) = v
					return nil
				}
			}
			return fmt.Errorf("%s = %q: want one of %s", label, v, strings.Join(choices, ", "))
		},
	}
}

func listField(section, label, help string, p func(c *config.ClientConfig) *[]string) field {
	return field{
		section: section, label: label, help: help, kind: kindList,
		get: func(c *config.ClientConfig) string { return strings.Join(*p(c), ", ") },
		set: func(c *config.ClientConfig, v string) error {
			var out []string
			for _, s := range strings.Split(v, ",") {
				if s = strings.TrimSpace(s); s != "" {
					out = append(out, s)
				}
			}
			*p(c) = out
			return nil
		},
	}
}

func agentNames() []string {
	names := make([]string, len(agents))
	for i, a := range agents {
		names[i] = a.name
	}
	return names
}

// settingsFields lists the Settings tab in order (dev-docs/spec.md §3.6).
func settingsFields() []field {
	return []field{
		{
			section: "Connection", label: "server", kind: kindText, env: "SUB2AGENT_SERVER",
			help: "sub2agentd address, e.g. https://sub2agent.example.com",
			get:  func(c *config.ClientConfig) string { return c.Server },
			set: func(c *config.ClientConfig, v string) error {
				v = strings.TrimSpace(v)
				if _, err := client.SessionURL(v); err != nil {
					return err
				}
				c.Server = v
				return nil
			},
		},
		{
			section: "Connection", label: "token", kind: kindSecret, env: "SUB2AGENT_TOKEN",
			help: "API key from the portal's My keys (sub_k_...)",
			get:  func(c *config.ClientConfig) string { return c.Token },
			set: func(c *config.ClientConfig, v string) error {
				v = strings.TrimSpace(v)
				if strings.ContainsAny(v, " \t\r\n") {
					return fmt.Errorf("token: a key has no spaces")
				}
				c.Token = v
				return nil
			},
		},
		{
			section: "Connection", label: "default_agent", kind: kindChoice, choices: agentNames(),
			help: "the agent the launcher starts on, and bare `sub` without a terminal runs",
			get:  func(c *config.ClientConfig) string { return c.DefaultAgent },
			set: func(c *config.ClientConfig, v string) error {
				if err := proto.ValidAgentName(v); err != nil {
					return err
				}
				c.DefaultAgent = v
				return nil
			},
		},
		{
			section: "Connection", label: "keepalive", kind: kindText,
			help: "ping interval; three silent intervals reconnect (empty: 20s)",
			get:  func(c *config.ClientConfig) string { return c.Keepalive },
			set: func(c *config.ClientConfig, v string) error {
				v = strings.TrimSpace(v)
				if err := config.ValidKeepalive(v); err != nil {
					return err
				}
				c.Keepalive = v
				return nil
			},
		},
		choiceField("Terminal", "predict", "local echo prediction for PTY sessions",
			[]string{config.PredictAdaptive, config.PredictAlways, config.PredictNever},
			func(c *config.ClientConfig) *string { return &c.Terminal.Predict }),
		choiceField("Policy", "shell", "deny refuses every shell command the agent sends",
			[]string{config.ShellAllow, config.ShellDeny},
			func(c *config.ClientConfig) *string { return &c.Policy.Shell }),
		listField("Policy", "deny_paths", "paths no tool may read or write, comma-separated",
			func(c *config.ClientConfig) *[]string { return &c.Policy.DenyPaths }),
		listField("Policy", "add_dirs", "extra directories tools may use besides the project",
			func(c *config.ClientConfig) *[]string { return &c.Policy.AddDirs }),
		choiceField("Tools", "profile", "tool set shown to the agent; auto matches the agent",
			[]string{"auto", "claude", "codex", "gemini", "pi", "generic"},
			func(c *config.ClientConfig) *string { return &c.Tools.Profile }),
		boolField("Tools", "bridge_local_mcp", "run project MCP servers locally and bridge them",
			func(c *config.ClientConfig) *bool { return &c.Tools.BridgeLocalMCP }),
		boolField("Project", "sync_instructions", "send CLAUDE.md / AGENTS.md and the like",
			func(c *config.ClientConfig) *bool { return &c.Project.SyncInstructions }),
		boolField("Project", "sync_skills", "send project skills and commands",
			func(c *config.ClientConfig) *bool { return &c.Project.SyncSkills }),
		boolField("Project", "sync_safe_settings", "send the safe part of project settings",
			func(c *config.ClientConfig) *bool { return &c.Project.SyncSafeSettings }),
		boolField("Project", "run_local_hooks", "run project hooks on this machine",
			func(c *config.ClientConfig) *bool { return &c.Project.RunLocalHooks }),
		boolField("Transcript", "mirror_local", "keep a local copy of every session transcript",
			func(c *config.ClientConfig) *bool { return &c.Transcript.MirrorLocal }),
		boolField("Transcript", "rewrite_tool_names", "rewrite remote tool names to native ones locally",
			func(c *config.ClientConfig) *bool { return &c.Transcript.RewriteToolNames }),
		{
			section: "Transcript", label: "cloud sync", kind: kindLogin,
			help: "Enter: sign in with your portal password (as `sub login`); x: turn off",
			get: func(c *config.ClientConfig) string {
				if c.Transcript.Key != "" {
					return "on"
				}
				return "off"
			},
			set: func(c *config.ClientConfig, v string) error {
				c.Transcript.Key = v
				return nil
			},
		},
	}
}

// maskSecret shows enough of a key to recognize it, never all of it.
func maskSecret(s string) string {
	if s == "" {
		return "(not set)"
	}
	keep := 8
	if len(s) <= keep+4 {
		keep = len(s) / 3
	}
	return s[:keep] + strings.Repeat("•", 6)
}
