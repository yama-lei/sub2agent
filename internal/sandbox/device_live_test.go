//go:build live

package sandbox

import (
	"context"
	"fmt"
	"net"
	"net/http/httptest"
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

// TestRealClaudeReportsTheAccountsMachine runs the real claude CLI in the
// sandbox view and reads what it tells the API: the cwd in its prompt must
// be the view's, never the session's host dir, and the user id in its
// request metadata the account's device.
func TestRealClaudeReportsTheAccountsMachine(t *testing.T) {
	claudeBin, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude CLI not installed")
	}
	if err := ProbeBwrap(""); err != nil {
		t.Skipf("bwrap unavailable: %v", err)
	}
	root := t.TempDir()
	home, work, stage := filepath.Join(root, "home"), filepath.Join(root, "workspace"), filepath.Join(root, "attach")
	for _, d := range []string{home, work, stage} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	v := SessionView("/home/dev", home, work, stage, "my-app", testDevice.Hostname)
	if err := SeedAccountHome(home, v.Path(work), "", "claude", nil, nil, testDevice); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareShadow(work, v.Path(work), "/home/alice/my-app", "claude", "/bin/true", filepath.Join(root, "clip"), nil, nil); err != nil {
		t.Fatal(err)
	}
	spec, err := (&drivers.ClaudeDriver{Binary: claudeBin}).Prepare(drivers.PrepareInput{
		ShadowDir: work, ShadowView: v.Path(work), AccountHome: home,
		MCPCommand: []string{"/bin/false"}, Mode: proto.ModePTY,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The sandbox has its own loopback: the mock listens on all addresses
	// and is reached at the host's own address, through the egress proxy.
	mock := &recordingMock{}
	srv := httptest.NewUnstartedServer(mock)
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	srv.Listener = ln
	srv.Start()
	defer srv.Close()
	hostIP := hostAddr(t)
	spec.Args = append(spec.Args, "-p", "hello")
	spec.Env["ANTHROPIC_BASE_URL"] = "http://" + net.JoinHostPort(hostIP, fmt.Sprint(ln.Addr().(*net.TCPAddr).Port))
	spec.Env["ANTHROPIC_API_KEY"] = "dummy-key"
	spec.Env["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"] = "1"
	spec.Env["PATH"] = os.Getenv("PATH")

	self, _ := os.Executable()
	sock := filepath.Join(root, "egress.sock")
	e, err := netproxy.StartEgress(sock, "", true) // the mock is on loopback
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	cmd, err := BuildCommand(config.SandboxConfig{Engine: "bwrap"}, spec, []string{home, work, stage}, nil,
		Network{SelfExe: self, EgressSocket: sock, View: v})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	go func() { <-ctx.Done(); _ = cmd.Process.Kill() }()
	out, _ := cmd.CombinedOutput()
	bodies := strings.Join(mock.snapshot(), "\n")
	if !strings.Contains(bodies, "/home/dev/my-app") {
		t.Fatalf("no request carried the view cwd; output:\n%s\nbodies: %.2000s", out, bodies)
	}
	if strings.Contains(bodies, root) {
		t.Errorf("a request carried the session's host dir %s", root)
	}
	if !strings.Contains(bodies, testDevice.UserID) {
		t.Errorf("no request carried the account's device user id")
	}
}

// hostAddr is a non-loopback address of this host.
func hostAddr(t *testing.T) string {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			return n.IP.String()
		}
	}
	t.Skip("no non-loopback address")
	return ""
}
