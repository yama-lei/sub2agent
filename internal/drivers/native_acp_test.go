package drivers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yama-lei/sub2agent/internal/proto"
)

func prepareOpencode(shadow, model string) (*LaunchSpec, error) {
	return NativeACP{Agent: "opencode", Binary: "opencode", Adapter: "opencode"}.Prepare(PrepareInput{
		Mode: proto.ModeACP, AccountHome: "/home", ShadowDir: shadow, ShadowView: "/view", Model: model, MCPCommand: []string{"shim"},
	})
}

func TestOpencodeIsConfiguredWithoutLocalTools(t *testing.T) {
	for model, want := range map[string]string{"claude-opus": "anthropic/claude-opus", "gpt-x": "openai/gpt-x", "openai/o": "openai/o"} {
		spec, err := prepareOpencode(t.TempDir(), model)
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			Model        string
			Instructions []string
			Permission   map[string]string
		}
		if err := json.Unmarshal([]byte(spec.Env["OPENCODE_CONFIG_CONTENT"]), &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Model != want || cfg.Permission["*"] != "deny" || cfg.Instructions[0] != "/view/AGENTS.md" {
			t.Errorf("%+v", cfg)
		}
		if len(spec.Env["OPENCODE_SERVER_PASSWORD"]) < 32 {
			t.Error("its server is open")
		}
	}
}

// opencode 1.19.6 loads .opencode/plugin of the project despite --pure and
// OPENCODE_DISABLE_PROJECT_CONFIG.
func TestOpencodeProjectPluginCannotRunOnTheServer(t *testing.T) {
	for _, name := range []string{".opencode/plugin/x.js", "opencode.json", "opencode.jsonc"} {
		shadow := t.TempDir()
		path := filepath.Join(shadow, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := prepareOpencode(shadow, ""); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// TestNativeACPLoadsSyncedSkills pins synced skills that pi and omp never
// loaded. Discovery stays off, so an account's own skills are not picked up.
func TestNativeACPLoadsSyncedSkills(t *testing.T) {
	for _, agent := range []string{"pi", "omp"} {
		for _, synced := range []bool{true, false} {
			shadow := t.TempDir()
			if synced {
				if err := os.MkdirAll(filepath.Join(shadow, ".agents", "skills", "x"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			d := NativeACP{Agent: agent, Binary: "pi", Adapter: agent}
			spec, err := d.Prepare(PrepareInput{Mode: proto.ModeACP, AccountHome: t.TempDir(), ShadowDir: shadow, MCPCommand: []string{"mcp"}})
			if err != nil {
				t.Fatal(err)
			}
			launch := strings.Join(spec.Args, " ")
			if agent == "pi" {
				raw, err := os.ReadFile(spec.Env["PI_ACP_PI_COMMAND"])
				if err != nil {
					t.Fatal(err)
				}
				launch = string(raw)
			}
			if !strings.Contains(launch, "--no-skills") {
				t.Errorf("%s: skill discovery is on: %s", agent, launch)
			}
			if got := strings.Contains(launch, "--skill .agents/skills"); got != synced {
				t.Errorf("%s: skills loaded: %v, want %v: %s", agent, got, synced, launch)
			}
			if strings.Contains(launch, "--skill .claude/skills") {
				t.Errorf("%s: a folder that is not there is loaded: %s", agent, launch)
			}
		}
	}
}
