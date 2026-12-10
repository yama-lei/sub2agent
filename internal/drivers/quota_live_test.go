//go:build live

package drivers

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

// TestLiveQuotaReadsParse runs this machine's own claude and agy quota
// reads, signed in as the developer, and parses what they answer now.
func TestLiveQuotaReadsParse(t *testing.T) {
	home, _ := os.UserHomeDir()
	for agent, parse := range map[string]func([]byte) (int, error){
		"claude": func(b []byte) (int, error) { w, err := ParseClaudeQuota(b); return len(w), err },
		"agy":    func(b []byte) (int, error) { w, err := ParseAgyQuota(b); return len(w), err },
	} {
		t.Run(agent, func(t *testing.T) {
			bin, err := exec.LookPath(agent)
			if err != nil {
				t.Skipf("no %s on PATH", agent)
			}
			spec, err := QuotaSpec(agent, bin, home, t.TempDir(), false)
			if err != nil {
				t.Fatal(err)
			}
			delete(spec.Env, "CLAUDE_CONFIG_DIR") // the developer's own sign-in
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, spec.Binary, spec.Args...)
			cmd.Dir = spec.WorkDir
			cmd.Env = os.Environ()
			out, err := cmd.Output()
			if err != nil {
				t.Logf("%s: %v", agent, err)
			}
			n, err := parse(out)
			if err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				t.Fatalf("%s gave no windows", agent)
			}
		})
	}
}
