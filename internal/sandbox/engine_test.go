package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/drivers"
	"github.com/yama-lei/sub2agent/internal/netproxy"
)

// TestBwrapUnavailableFailsClosed pins a silent downgrade: with
// engine = "bwrap" and a bwrap that cannot run (missing, or blocked by
// AppArmor), sessions ran the vendor CLI on the host with no sandbox.
func TestBwrapUnavailableFailsClosed(t *testing.T) {
	missing := config.SandboxConfig{Engine: "bwrap", BwrapPath: filepath.Join(t.TempDir(), "no-bwrap")}
	if err := CheckEngine(missing); err == nil {
		t.Error("CheckEngine accepted a missing bwrap")
	}
	spec := &drivers.LaunchSpec{Binary: "/bin/true", WorkDir: t.TempDir()}
	if cmd, err := BuildCommand(missing, spec, nil, nil, Network{}); err == nil {
		t.Errorf("BuildCommand fell back to an unsandboxed command: %v", cmd.Args)
	}
	for _, eng := range []string{"", "auto", "docker", "BWRAP"} {
		if err := CheckEngine(config.SandboxConfig{Engine: eng}); err == nil {
			t.Errorf("CheckEngine accepted engine %q", eng)
		}
	}
	if err := CheckEngine(config.SandboxConfig{Engine: "none"}); err != nil {
		t.Errorf("explicit engine none rejected: %v", err)
	}
}

// TestSandboxEnvDoesNotLeakMasterKey pins an env leak: the vendor CLI
// inherited the whole server environment, master key and database DSN
// included, where a prompt-injected model could print it.
func TestSandboxEnvDoesNotLeakMasterKey(t *testing.T) {
	secrets := map[string]string{
		"SUB2AGENTD_MASTER_KEY": "MASTER-KEY-VALUE",
		"AWS_SECRET_ACCESS_KEY": "AWS-SECRET-VALUE",
		"DATABASE_URL":          "postgres://u:DB-PASSWORD@db/x",
		"ANTHROPIC_API_KEY":     "SERVER-OWN-API-KEY",
	}
	for k, v := range secrets {
		t.Setenv(k, v)
	}
	t.Setenv("LANG", "C.UTF-8")
	home := t.TempDir()
	cfg := config.SandboxConfig{Engine: "none"}
	if ProbeBwrap("") == nil {
		cfg = config.SandboxConfig{Engine: "bwrap"}
	}
	spec := &drivers.LaunchSpec{Binary: "env", WorkDir: home, Env: map[string]string{"HOME": home, "PATH": os.Getenv("PATH")}}
	netw := testNetwork(t, home)
	cmd, err := BuildCommand(cfg, spec, []string{home}, nil, netw)
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("env: %v: %s", err, stderr.String())
	}
	for k, v := range secrets {
		if strings.Contains(string(out), v) {
			t.Errorf("%s reached the sandboxed CLI", k)
		}
	}
	for _, want := range []string{"HOME=" + home, "LANG=C.UTF-8"} {
		if !strings.Contains(string(out), want+"\n") {
			t.Errorf("%s missing from the sandbox env", want)
		}
	}
}

// TestSandboxHidesHostSecrets runs where bwrap works (CI, Docker, a host
// with the AppArmor profile): host credential files must not be visible.
func TestSandboxHidesHostSecrets(t *testing.T) {
	if err := ProbeBwrap(""); err != nil {
		t.Skipf("bwrap unavailable here: %v", err)
	}
	home := t.TempDir()
	spec := &drivers.LaunchSpec{Binary: "sh", WorkDir: home, Args: []string{"-c", "ls -a /etc /root /home 2>&1; id -u; cat /proc/1/cmdline"}, Env: map[string]string{"HOME": home, "PATH": "/usr/bin:/bin"}}
	cmd, err := BuildCommand(config.SandboxConfig{Engine: "bwrap"}, spec, []string{home}, nil, testNetwork(t, home))
	if err != nil {
		t.Fatal(err)
	}
	out, _ := cmd.CombinedOutput()
	for _, leak := range []string{"shadow", "sudoers", "ssh_host", "sub2agent"} {
		if strings.Contains(string(out), leak) {
			t.Errorf("host file %q visible in the sandbox:\n%s", leak, out)
		}
	}
	if strings.Contains(string(out), "/sbin/init") || strings.Contains(string(out), "/systemd") {
		t.Errorf("host pid 1 visible in the sandbox:\n%s", out)
	}
}

// TestBwrapDoesNotRebindSystemPaths pins a launch failure seen in Docker:
// the CLI auto-bind re-mounted /usr/bin/env, a symlink inside the already
// bound /usr, and bwrap refused ("Can't mount on symlink destination").
func TestBwrapDoesNotRebindSystemPaths(t *testing.T) {
	envBin, err := exec.LookPath("env")
	if err != nil {
		t.Skip("no env binary")
	}
	home := t.TempDir()
	args, err := bwrapArgs(&drivers.LaunchSpec{Binary: "env", WorkDir: home}, []string{home}, []string{"/usr/share", home + "/ro"}, Network{SelfExe: "/usr/bin/true", EgressSocket: home + "/egress.sock"})
	if err != nil {
		t.Fatal(err)
	}
	for i, a := range args {
		if a == "--ro-bind" && i+1 < len(args) && (args[i+1] == envBin || args[i+1] == "/usr/share") {
			t.Errorf("system path %s bound again: %v", args[i+1], args)
		}
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--bind "+home+" "+home) || !strings.Contains(joined, "--chdir "+home+" -- ") {
		t.Errorf("workspace bind or command missing: %s", joined)
	}
}

// testNetwork starts an egress proxy for a test sandbox and returns the
// launch network, with this test binary as the forwarder.
func testNetwork(t *testing.T, dir string) Network {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "egress.sock")
	e, err := netproxy.StartEgress(sock, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return Network{SelfExe: self, EgressSocket: sock}
}

// TestBwrapRunsCLIBehindSymlinkedDir pins a live failure: codex installed
// under ~/.nvm, itself a symlink to another disk, made bwrap abort with
// "Can't create file at …/bin/codex": a bind target cannot go through a
// symlink the sandbox does not have.
func TestBwrapRunsCLIBehindSymlinkedDir(t *testing.T) {
	if err := ProbeBwrap(""); err != nil {
		t.Skipf("bwrap unavailable: %v", err)
	}
	base := t.TempDir()
	real := filepath.Join(base, "disk", "nvm")
	if err := os.MkdirAll(filepath.Join(real, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(real, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	// bin/tool -> ../lib/tool.sh, reached through home/.nvm -> disk/nvm.
	if err := os.WriteFile(filepath.Join(real, "lib", "tool.sh"), []byte("#!/bin/sh\necho TOOL-RAN\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../lib/tool.sh", filepath.Join(real, "bin", "tool")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "home"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "home", ".nvm")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(base, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	spec := &drivers.LaunchSpec{Binary: filepath.Join(link, "bin", "tool"), WorkDir: work, Env: map[string]string{}}
	cmd, err := BuildCommand(config.SandboxConfig{Engine: "bwrap"}, spec, []string{work}, []string{filepath.Join(link, "bin")}, testNetwork(t, work))
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.CombinedOutput()
	if !strings.Contains(string(out), "TOOL-RAN") {
		t.Errorf("CLI behind a symlinked dir did not run (%v):\n%s", err, out)
	}
}

// TestBwrapNestedWritableBindStaysWritable: a read-only bind of a parent
// directory must not cover a writable bind inside it, whatever their order.
func TestBwrapNestedWritableBindStaysWritable(t *testing.T) {
	if err := ProbeBwrap(""); err != nil {
		t.Skipf("bwrap unavailable: %v", err)
	}
	parent := t.TempDir()
	work := filepath.Join(parent, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	spec := &drivers.LaunchSpec{Binary: "/bin/sh", Args: []string{"-c", "echo x > out && echo WROTE"}, WorkDir: work, Env: map[string]string{}}
	cmd, err := BuildCommand(config.SandboxConfig{Engine: "bwrap"}, spec, []string{work}, []string{parent}, testNetwork(t, work))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := cmd.CombinedOutput(); !strings.Contains(string(out), "WROTE") {
		t.Errorf("writable bind covered by its read-only parent (%v):\n%s", err, out)
	}
}
