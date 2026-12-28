package drivers

import (
	"encoding/json"
	"os"
	"path/filepath"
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
