package drivers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/syncpolicy"
)

// NativeACP is explicitly configured by the operator. The ACP adapter for pi
// spawns a second process. Its stdio MCP configuration lives in the shadow.
type NativeACP struct {
	Agent, Binary, Adapter string
}

// IsNativeACP tells whether agent runs through NativeACP.
func IsNativeACP(agent string) bool {
	return agent == "pi" || agent == "omp" || agent == "opencode"
}

func (d NativeACP) Name() string               { return d.Agent }
func (d NativeACP) DefaultToolProfile() string { return "generic" }
func (d NativeACP) SupportsMode(m proto.Mode) bool {
	return m == proto.ModeACP && d.Adapter != "" && IsNativeACP(d.Agent)
}
func (d NativeACP) Prepare(in PrepareInput) (*LaunchSpec, error) {
	if !d.SupportsMode(in.Mode) || len(in.MCPCommand) == 0 || len(in.ExtraArgs) != 0 {
		return nil, fmt.Errorf("invalid %s ACP launch", d.Agent)
	}
	spec := &LaunchSpec{Binary: d.Adapter, WorkDir: in.ShadowDir, Env: map[string]string{"HOME": in.AccountHome}, ACP: &ACPLaunch{}}
	if d.Agent == "omp" {
		spec.Args = []string{"acp", "--no-tools", "--no-extensions", "--no-lsp", "--no-skills", "--no-rules", "--only-mcp", "remote", "--offline", "--no-title"}
		spec.Args = append(spec.Args, skillArgs(in.ShadowDir)...)
		if in.Model != "" {
			spec.Args = append(spec.Args, "--model", in.Model)
		}
		return spec, nil
	}
	if d.Agent == "opencode" {
		env, err := opencodeEnv(in)
		if err != nil {
			return nil, err
		}
		for k, v := range env {
			spec.Env[k] = v
		}
		spec.Args = []string{"acp", "--pure", "--hostname", "127.0.0.1", "--mdns=false"}
		return spec, nil
	}
	if d.Binary == "" {
		return nil, fmt.Errorf("missing pi binary")
	}
	if _, err := (&PiDriver{Binary: d.Binary}).Prepare(in); err != nil {
		return nil, err
	}
	wrapper := filepath.Join(in.ShadowDir, ".s2a-bin", "pi-rpc")
	if err := os.MkdirAll(filepath.Dir(wrapper), 0700); err != nil {
		return nil, err
	}
	script := `#!/bin/sh
set -eu
if [ -n "$S2A_PI_MODEL" ]; then set -- "$@" --model "$S2A_PI_MODEL"; fi
exec "$S2A_PI_BIN" --approve --no-builtin-tools --no-extensions -e builtin:mcp --no-prompt-templates --no-skills ` + strings.Join(skillArgs(in.ShadowDir), " ") + ` "$@"
`
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		return nil, err
	}
	spec.Env["S2A_PI_BIN"] = d.Binary
	spec.Env["S2A_PI_MODEL"] = in.Model
	spec.Env["PI_ACP_PI_COMMAND"] = wrapper
	spec.Env["PI_ACP_ENABLE_EMBEDDED_CONTEXT"] = "true"
	spec.Env["PI_SKIP_VERSION_CHECK"] = "1"
	spec.Env["PI_CODING_AGENT_DIR"] = filepath.Join(in.AccountHome, ".pi", "agent")
	return spec, nil
}

// skillArgs loads the synced skills by name, while --no-skills keeps discovery
// off. The folders are fixed names, relative to the shadow the CLI runs in, so
// they need no quoting in the wrapper script.
func skillArgs(shadowDir string) []string {
	var args []string
	for _, root := range syncpolicy.SkillRoots() {
		if fi, err := os.Stat(filepath.Join(shadowDir, filepath.FromSlash(root))); err == nil && fi.IsDir() {
			args = append(args, "--skill", root)
		}
	}
	return args
}

// opencodeFiles hold settings, commands and plugins of a project.
var opencodeFiles = []string{".opencode", "opencode.json", "opencode.jsonc"}

// opencodeEnv configures opencode without a file. No config, command or
// plugin of the project is read: a command template may run a shell where
// opencode runs, which is where the account's key is. Its own tools that
// touch files or start programs are denied, to subagents as well.
func opencodeEnv(in PrepareInput) (map[string]string, error) {
	// Sync lets none of them through. opencode 1.19.6 runs plugins of the
	// project even when told not to, so one that is here must stop it.
	for _, name := range opencodeFiles {
		if _, err := os.Lstat(filepath.Join(in.ShadowDir, name)); !os.IsNotExist(err) {
			return nil, fmt.Errorf("the workspace on the server must not hold %s", name)
		}
	}
	shown := in.ShadowView
	if shown == "" {
		shown = in.ShadowDir
	}
	cfg := map[string]any{
		"share":             "disabled",
		"autoupdate":        false,
		"snapshot":          false,
		"formatter":         false,
		"lsp":               false,
		"enabled_providers": []string{"openai", "anthropic"},
		"instructions":      []string{filepath.Join(shown, "AGENTS.md")},
		// The last rule that matches wins, and opencode keeps the order of
		// the keys, which is sorted here: "*" comes first.
		"permission": map[string]string{"*": "deny", "remote_*": "allow", "webfetch": "allow"},
		"agent": map[string]any{
			// What it spends is in no record that could be metered.
			"title": map[string]any{"disable": true},
			// Only these two start subagents, as in opencode itself.
			"build": map[string]any{"permission": map[string]string{"task": "allow", "todowrite": "allow"}},
			"plan": map[string]any{"permission": map[string]string{
				"task": "allow", "todowrite": "allow", "remote_Edit": "deny", "remote_Write": "deny",
			}},
		},
	}
	nestSettings(cfg, in.UserSettings)
	if in.Model != "" {
		cfg["model"] = opencodeModel(in.Model)
	}
	content, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	// Its HTTP server cannot be switched off.
	password, err := crypto.RandomHex(24)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"OPENCODE_CONFIG_CONTENT":          string(content),
		"OPENCODE_SERVER_PASSWORD":         password,
		"OPENCODE_DISABLE_PROJECT_CONFIG":  "1",
		"OPENCODE_DISABLE_CLAUDE_CODE":     "1",
		"OPENCODE_DISABLE_EXTERNAL_SKILLS": "1",
		"OPENCODE_DISABLE_AUTOUPDATE":      "1",
		"OPENCODE_DISABLE_MODELS_FETCH":    "1",
		"OPENCODE_DISABLE_LSP_DOWNLOAD":    "1",
	}, nil
}

// opencodeModel adds the provider that opencode wants before a model's name.
func opencodeModel(model string) string {
	switch {
	case strings.Contains(model, "/"):
		return model
	case strings.HasPrefix(model, "claude"):
		return "anthropic/" + model
	}
	return "openai/" + model
}
