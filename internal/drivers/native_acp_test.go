package drivers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yama-lei/sub2agent/internal/proto"
)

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
