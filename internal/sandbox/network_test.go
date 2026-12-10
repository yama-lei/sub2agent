package sandbox

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/drivers"
	"github.com/yama-lei/sub2agent/internal/netproxy"
)

// testMainHook lets live tests make the binary serve a helper role.
var testMainHook func() bool

// TestMain lets the test binary act as sub2agentd's in-sandbox forwarder.
func TestMain(m *testing.M) {
	if testMainHook != nil && testMainHook() {
		return
	}
	if len(os.Args) > 1 && os.Args[1] == NetFwdCommand {
		if err := RunNetFwd(os.Args[2:]); err != nil {
			os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(125)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestSandboxCannotReachHostLoopback pins the sandbox network boundary:
// with --share-net the CLI reached every service on the host's loopback
// (the admin API, databases, other sessions' bridges) and the LAN. Now its
// only route out is the session's egress proxy.
func TestSandboxCannotReachHostLoopback(t *testing.T) {
	if err := ProbeBwrap(""); err != nil {
		t.Skipf("bwrap unavailable here: %v", err)
	}
	wget, err := exec.LookPath("wget")
	if err != nil {
		t.Skip("no wget")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "HOST-LOOPBACK-SERVICE") }))
	defer host.Close()

	run := func(allowPrivate bool) string {
		dir := t.TempDir()
		sock := filepath.Join(dir, "egress.sock")
		e, err := netproxy.StartEgress(sock, "", allowPrivate)
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		// NO_PROXY lists loopback (the sandbox's own); GNU wget honours it,
		// BusyBox wget does not, so the proxied try clears it.
		script := "env -u http_proxy -u HTTP_PROXY " + wget + " -q -T 3 -O- " + host.URL + "; echo direct=$?; " +
			"env -u no_proxy -u NO_PROXY " + wget + " -q -T 3 -O- " + host.URL + "; echo proxied=$?"
		spec := &drivers.LaunchSpec{Binary: "sh", Args: []string{"-c", script}, WorkDir: dir, Env: map[string]string{"HOME": dir, "PATH": "/usr/bin:/bin"}}
		cmd, err := BuildCommand(config.SandboxConfig{Engine: "bwrap"}, spec, []string{dir}, nil, Network{SelfExe: self, EgressSocket: sock})
		if err != nil {
			t.Fatal(err)
		}
		out, _ := cmd.CombinedOutput()
		return string(out)
	}

	blocked := run(false)
	if strings.Contains(blocked, "HOST-LOOPBACK-SERVICE") || strings.Contains(blocked, "direct=0") || strings.Contains(blocked, "proxied=0") {
		t.Errorf("sandbox reached a host loopback service:\n%s", blocked)
	}
	// With the policy off the same request goes through the forwarder and
	// the egress proxy, which proves the route exists and the block above
	// is the policy, not a broken chain.
	open := run(true)
	if strings.Count(open, "HOST-LOOPBACK-SERVICE") != 1 || !strings.Contains(open, "proxied=0") || strings.Contains(open, "direct=0") {
		t.Errorf("proxied request did not go through the egress chain:\n%s", open)
	}
}

// TestBwrapLaunchHasNoHostNetwork checks the launch line hermetically: no
// --share-net, the CLI runs under the forwarder, and a sandbox without an
// egress socket is refused rather than given the host network.
func TestBwrapLaunchHasNoHostNetwork(t *testing.T) {
	dir := t.TempDir()
	spec := &drivers.LaunchSpec{Binary: "true", WorkDir: dir}
	args, err := bwrapArgs(spec, []string{dir}, nil, Network{SelfExe: "/opt/s2a/sub2agentd", EgressSocket: filepath.Join(dir, "egress.sock")})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "--share-net") || !strings.Contains(joined, "--unshare-all") {
		t.Errorf("sandbox shares the host network: %s", joined)
	}
	if !strings.Contains(joined, "-- /opt/s2a/sub2agentd "+NetFwdCommand+" "+filepath.Join(dir, "egress.sock")+" "+SandboxProxyAddr+" -- true") {
		t.Errorf("CLI not started under the forwarder: %s", joined)
	}
	if _, err := bwrapArgs(spec, []string{dir}, nil, Network{}); err == nil {
		t.Error("a launch without an egress socket was allowed")
	}
}
