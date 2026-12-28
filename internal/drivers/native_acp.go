package drivers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/syncpolicy"
)

// NativeACP is explicitly configured by the operator. The ACP adapter for pi
// spawns a second process. Its stdio MCP configuration lives in the shadow.
type NativeACP struct {
	Agent, Binary, Adapter string
}

func (d NativeACP) Name() string               { return d.Agent }
func (d NativeACP) DefaultToolProfile() string { return "generic" }
func (d NativeACP) SupportsMode(m proto.Mode) bool {
	return m == proto.ModeACP && d.Adapter != "" && (d.Agent == "pi" || d.Agent == "omp")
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
