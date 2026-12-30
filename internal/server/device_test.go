package server_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/sandbox"
	"github.com/yama-lei/sub2agent/internal/shim"
)

// TestMain lets the test binary stand in for sub2agentd inside the
// sandbox, where it runs as the network forwarder.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == sandbox.NetFwdCommand {
		if err := sandbox.RunNetFwd(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(125)
		}
		os.Exit(0)
	}
	// Agents start the MCP server by this binary, too.
	if len(os.Args) > 1 && os.Args[1] == shim.CommandMCP {
		if err := shim.RunMCP(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	// And agy starts its edit hook by it.
	if len(os.Args) > 1 && os.Args[1] == shim.CommandEditHook {
		shim.RunEditHook(os.Args[2:], os.Stdin, os.Stdout)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestOneAccountIsOneMachineAcrossSessions pins the live failure behind
// the stable device (dev-docs/spec.md §10.3): every session of one account
// ran under a fresh /tmp/sub2agent-sess-* HOME and cwd, which the model saw
// in its prompt and the client in shadow_cwd and staged paths, with the
// container's id for hostname and a new Claude Code userID each time. Two
// sessions of one account must now show one HOME, cwd, hostname and device.
func TestOneAccountIsOneMachineAcrossSessions(t *testing.T) {
	if err := sandbox.ProbeBwrap(""); err != nil {
		t.Skipf("bwrap unavailable: %v", err)
	}
	tmp := t.TempDir()
	cli := filepath.Join(tmp, "claude")
	script := `#!/bin/sh
read p
uid=$(sed -n 's/.*"userID": *"\([0-9a-f]*\)".*/\1/p' "$HOME/.claude.json")
echo "OUT|$HOME|$(pwd)|$(cat /proc/sys/kernel/hostname)|$uid|$(cat "$p")|END"
`
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := startTestServer(t, map[string]string{"claude": cli}, func(c *config.ServerConfig) {
		c.Sandbox.Engine = "bwrap"
		c.Sandbox.Home = "/home/dev"
	})

	run := func() (welcomeCwd, staged, seen string) {
		rc := srv.dialRaw(t)
		rc.send(proto.FrameHello, validHello("claude", "/home/alice/code/my-app"))
		w := rc.waitFor(proto.FrameWelcome, 10*time.Second)
		var wp proto.WelcomePayload
		if err := json.Unmarshal(w.Payload, &wp); err != nil {
			t.Fatal(err)
		}
		rc.send(proto.FrameSyncBundle, proto.SyncBundlePayload{})
		rc.send(proto.FrameMCPToolsSync, map[string]any{"tools": []any{}})
		rc.send(proto.FrameFileStage, map[string]string{
			"req_id": "r1", "filename": "shot.png", "data_b64": base64.StdEncoding.EncodeToString([]byte("PIXELS")),
		})
		var sp struct {
			RemotePath string `json:"remote_path"`
		}
		if err := json.Unmarshal(rc.waitFor(proto.FrameFileStaged, 10*time.Second).Payload, &sp); err != nil {
			t.Fatal(err)
		}
		rc.send(proto.FramePTYIn, map[string]string{"data_b64": base64.StdEncoding.EncodeToString([]byte(sp.RemotePath + "\n"))})
		var out strings.Builder
		deadline := time.Now().Add(15 * time.Second)
		for !strings.Contains(out.String(), "|END") {
			if time.Now().After(deadline) {
				t.Fatalf("no report from the CLI; output so far:\n%s", out.String())
			}
			env, err := rc.next(time.Until(deadline))
			if err != nil {
				t.Fatalf("reading output: %v\n%s", err, out.String())
			}
			if env.Type == proto.FramePTYOut {
				var p struct {
					Data string `json:"data_b64"`
				}
				_ = json.Unmarshal(env.Payload, &p)
				b, _ := base64.StdEncoding.DecodeString(p.Data)
				out.Write(b)
			}
		}
		s := out.String()
		s = s[strings.LastIndex(s, "OUT|"):]
		return wp.ShadowCwd, sp.RemotePath, s[:strings.Index(s, "|END")]
	}

	cwd1, staged1, seen1 := run()
	cwd2, staged2, seen2 := run()
	for _, c := range []string{cwd1, cwd2} {
		if c != "/home/dev/my-app" {
			t.Errorf("welcome shadow_cwd = %q, want /home/dev/my-app", c)
		}
	}
	for _, p := range []string{staged1, staged2} {
		if !strings.HasPrefix(p, sandbox.StageView+"/") || !strings.HasSuffix(p, "-shot.png") {
			t.Errorf("staged remote_path = %q, want under %s", p, sandbox.StageView)
		}
	}
	f := strings.Split(seen1, "|")
	if len(f) != 6 || f[1] != "/home/dev" || f[2] != "/home/dev/my-app" || !strings.HasPrefix(f[3], "dev-") || len(f[4]) != 64 || f[5] != "PIXELS" {
		t.Fatalf("first session saw %q", seen1)
	}
	if seen2 != seen1 {
		t.Fatalf("sessions of one account saw different machines:\n  %s\n  %s", seen1, seen2)
	}
}
