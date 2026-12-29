//go:build live

package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/drivers"
	"github.com/yama-lei/sub2agent/internal/netproxy"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// TestRealCLIReachesVendorThroughEgress runs each installed vendor CLI under
// bwrap exactly as a session does (own network namespace, the _netns-fwd
// forwarder, the egress proxy with private ranges blocked) on the host's
// real account, and expects a model reply: the CLI must honour the proxy
// variables and get through. LIVE_UPSTREAM_PROXY, if set, is the egress
// upstream (the host's own proxy). Spends a little real quota.
func TestRealCLIReachesVendorThroughEgress(t *testing.T) {
	if err := ProbeBwrap(""); err != nil {
		t.Skipf("bwrap unavailable: %v", err)
	}
	userHome, _ := os.UserHomeDir()
	const prompt = "Reply with exactly the word PONG and nothing else."
	cases := []struct {
		agent, bin, configDir string
		driver                drivers.Driver
		args                  func(spec []string) []string
	}{
		{"claude", "claude", filepath.Join(userHome, ".claude"), &drivers.ClaudeDriver{},
			func(a []string) []string { return append(a, "-p", prompt) }},
		{"codex", "codex", filepath.Join(userHome, ".codex"), &drivers.CodexDriver{},
			func(a []string) []string {
				return append(append([]string{"exec", "--skip-git-repo-check"}, a...), prompt)
			}},
		{"agy", "agy", filepath.Join(userHome, ".gemini", "antigravity-cli"), &drivers.AgyDriver{},
			func(a []string) []string { return append(a, "-p", prompt) }},
	}
	for _, c := range cases {
		t.Run(c.agent, func(t *testing.T) {
			bin, err := exec.LookPath(c.bin)
			if err != nil {
				t.Skipf("%s not installed", c.bin)
			}
			if _, err := os.Stat(c.configDir); err != nil {
				t.Skipf("no %s account on this host", c.agent)
			}
			root := t.TempDir()
			shadow, home := filepath.Join(root, "workspace"), filepath.Join(root, "home")
			if err := os.MkdirAll(shadow, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := SeedAccountHome(home, shadow, c.configDir, c.agent, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := PrepareShadow(shadow, shadow, "/home/tenant/project", c.agent, "/bin/true", filepath.Join(root, "clip"), nil, nil); err != nil {
				t.Fatal(err)
			}
			switch d := c.driver.(type) {
			case *drivers.ClaudeDriver:
				d.Binary = bin
			case *drivers.CodexDriver:
				d.Binary = bin
			case *drivers.AgyDriver:
				d.Binary = bin
			}
			spec, err := c.driver.Prepare(drivers.PrepareInput{ShadowDir: shadow, AccountHome: home, MCPCommand: []string{"/bin/false"}, Mode: proto.ModePTY})
			if err != nil {
				t.Fatal(err)
			}
			spec.Args = c.args(spec.Args)
			if sh := os.Getenv("LIVE_SHELL"); sh != "" { // debugging aid
				spec.Binary, spec.Args = "/bin/sh", []string{"-c", sh}
			}
			spec.Env["TERM"] = "dumb"
			// Interpreted CLIs (codex is a node script) need their runtime.
			var ro []string
			if real, err := filepath.EvalSymlinks(bin); err == nil && strings.HasSuffix(real, ".js") {
				node, err := exec.LookPath("node")
				if err != nil {
					t.Skip("node not found")
				}
				ro = append(ro, filepath.Dir(node), filepath.Dir(filepath.Dir(filepath.Dir(real))))
				spec.Env["PATH"] = filepath.Dir(node) + ":/usr/local/bin:/usr/bin:/bin"
			}

			sock := filepath.Join(root, "egress.sock")
			e, err := netproxy.StartEgress(sock, os.Getenv("LIVE_UPSTREAM_PROXY"), false)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			self, _ := os.Executable()
			engine, netw := "bwrap", Network{SelfExe: self, EgressSocket: sock}
			if os.Getenv("LIVE_ENGINE") == "none" { // to tell sandbox faults from account faults
				engine = "none"
				if netw.HostProxyURL, err = e.ListenTCP(); err != nil {
					t.Fatal(err)
				}
			}
			cmd, err := BuildCommand(config.SandboxConfig{Engine: engine}, spec, []string{shadow, home, root}, ro, netw)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			built := cmd
			cmd = exec.CommandContext(ctx, built.Path, built.Args[1:]...)
			cmd.Env, cmd.Dir = built.Env, built.Dir
			if cmd.Env == nil {
				t.Fatal("BuildCommand returned no explicit environment")
			}
			out, err := cmd.CombinedOutput()
			for _, dead := range []string{"Not logged in", "could not be refreshed", "Authentication required"} {
				if !replied(string(out)) && strings.Contains(string(out), dead) {
					t.Skipf("the host's %s login is unusable (%q): log in again; not a sandbox fault", c.agent, dead)
				}
			}
			if !replied(string(out)) {
				t.Errorf("%s got no model reply through the egress chain (err=%v):\n%s", c.agent, err, tail(string(out), 3000))
			}
		})
	}
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

// replied reports whether the model's answer is a line of its own; the
// prompt, which some CLIs echo, only contains the word inside a sentence.
func replied(out string) bool {
	for _, l := range strings.Split(out, "\n") {
		if strings.Trim(strings.TrimSpace(l), "*`.") == "PONG" {
			return true
		}
	}
	return false
}
