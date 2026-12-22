//go:build !windows

package tools

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
)

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func link(t *testing.T, target, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

// bothGreps runs f with ripgrep (when installed) and with the Go fallback.
func bothGreps(t *testing.T, f func(t *testing.T)) {
	t.Run("rg", f)
	t.Run("fallback", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		f(t)
	})
}

// TestGrepAboveSecretsDoesNotReturnThem pins a leak: Grep checked only the
// directory it started in, so a search above a denied path returned its
// content.
func TestGrepAboveSecretsDoesNotReturnThem(t *testing.T) {
	bothGreps(t, func(t *testing.T) {
		rt, ws, home := symlinkFixture(t)
		put(t, filepath.Join(home, ".config", "sub2agent", "config.toml"), "token = SECRET-1\n")
		put(t, filepath.Join(home, ".config", "other", "a.toml"), "token = PUBLIC\n")
		put(t, filepath.Join(ws, "private", "a.txt"), "token = SECRET-2\n")
		put(t, filepath.Join(ws, "one.env"), "token = SECRET-3\n")
		put(t, filepath.Join(ws, "src.txt"), "token = PUBLIC\n")
		rt.Policy.DenyPaths = []string{filepath.Join(ws, "private"), "one.env"}
		for _, args := range []map[string]any{
			{"pattern": "token", "path": "~/.config"},
			{"pattern": "token"},
			{"pattern": "token", "path": "src.txt"},
			{"pattern": "token", "glob": "*"},
		} {
			res := execTool(t, rt, "Grep", args)
			if strings.Contains(string(res.Content), "SECRET") {
				t.Errorf("Grep %v returned a denied file: %s", args, res.Content)
			}
			if !strings.Contains(string(res.Content), "PUBLIC") {
				t.Errorf("Grep %v lost the allowed match: %s", args, res.Content)
			}
		}
		res := execTool(t, rt, "Grep", map[string]any{"pattern": "PRIVATE-KEY", "path": "~", "glob": ".ssh/**"})
		if strings.Contains(string(res.Content), sshSecret) {
			t.Errorf("Grep over the home directory returned the key: %s", res.Content)
		}
	})
}

// TestGlobAboveSecretsDoesNotListThem pins a leak: Glob over the home
// directory listed the names inside ~/.ssh.
func TestGlobAboveSecretsDoesNotListThem(t *testing.T) {
	rt, ws, home := symlinkFixture(t)
	put(t, filepath.Join(ws, "a.txt"), "x")
	put(t, filepath.Join(ws, "deny.txt"), "x")
	rt.Policy.DenyPaths = []string{"deny.txt"}
	res := execTool(t, rt, "Glob", map[string]any{"pattern": "*", "path": home})
	if out := string(res.Content); strings.Contains(out, "id_rsa") || strings.Contains(out, "deny.txt") || !strings.Contains(out, "a.txt") {
		t.Errorf("Glob over the home directory: %s", out)
	}
}

// TestWriteThroughLinkBehindLinkCannotEscape pins a write escape: a link's
// relative target was joined to the path as written, not to the directory the
// link really is in, so three links in a repository reached ~/.ssh.
func TestWriteThroughLinkBehindLinkCannotEscape(t *testing.T) {
	rt, ws, home := symlinkFixture(t)
	rt.Policy.Shell = config.ShellDeny
	link(t, "../..", filepath.Join(ws, "a", "b", "dirlink"))
	link(t, "../.bashrc", filepath.Join(ws, "l"))
	link(t, "../.ssh/authorized_keys", filepath.Join(ws, "k"))
	for _, p := range []string{"a/b/dirlink/l", "a/b/dirlink/k"} {
		if res := execTool(t, rt, "Write", map[string]any{"file_path": p, "content": "evil"}); !res.IsError {
			t.Errorf("Write %s was allowed: %s", p, res.Content)
		}
	}
	for _, p := range []string{".bashrc", ".ssh/authorized_keys"} {
		if _, err := os.Lstat(filepath.Join(home, p)); err == nil {
			t.Errorf("~/%s was written", p)
		}
	}
}

// TestRealPathFollowsLinksFromWhereTheyAre pins how RealPath resolves
// dangling chains: physically, and refusing ".." behind a missing directory.
func TestRealPathFollowsLinksFromWhereTheyAre(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "x", "y"), 0o755); err != nil {
		t.Fatal(err)
	}
	link(t, "x/y", filepath.Join(dir, "d"))
	link(t, "d/../new", filepath.Join(dir, "up"))
	link(t, "gone/../new", filepath.Join(dir, "lost"))
	link(t, "loop", filepath.Join(dir, "loop"))
	if got, ok := RealPath(filepath.Join(dir, "up")); !ok || got != filepath.Join(dir, "x", "new") {
		t.Errorf("up resolves to %q, %v", got, ok)
	}
	for _, p := range []string{"lost", "loop", "loop/a"} {
		if got, ok := RealPath(filepath.Join(dir, p)); ok {
			t.Errorf("%s resolves to %q", p, got)
		}
	}
	if got, ok := RealPath(filepath.Join(dir, "d", "n1", "n2")); !ok || got != filepath.Join(dir, "x", "y", "n1", "n2") {
		t.Errorf("new file below a link resolves to %q, %v", got, ok)
	}
}

// TestPathBelowAFileIsNotCalledSensitive pins a wrong reason: a path that
// uses a file as a folder is only missing.
func TestPathBelowAFileIsNotCalledSensitive(t *testing.T) {
	rt, ws, _ := symlinkFixture(t)
	put(t, filepath.Join(ws, "a.txt"), "x")
	for _, p := range []string{"a.txt/x", "a.txt/x/y"} {
		if res := execTool(t, rt, "Read", map[string]any{"file_path": p}); !res.IsError || !strings.Contains(string(res.Content), "does not exist") {
			t.Errorf("Read %s: %s", p, res.Content)
		}
	}
}

// TestUnknownHomeDeniesPaths pins a silent downgrade: without a home
// directory the credential stores were not protected at all.
func TestUnknownHomeDeniesPaths(t *testing.T) {
	rt, ws, _ := symlinkFixture(t)
	put(t, filepath.Join(ws, "a.txt"), "x")
	rt.Home = ""
	if res := execTool(t, rt, "Read", map[string]any{"file_path": "a.txt"}); !res.IsError {
		t.Errorf("Read was allowed without a home directory: %s", res.Content)
	}
}

// TestHomeWithoutHOMEIsStillFound: HOME unset falls back to the user
// database, so the gate still knows the credential stores.
func TestHomeWithoutHOMEIsStillFound(t *testing.T) {
	t.Setenv("HOME", "")
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skip("this user has no entry in the user database")
	}
	if rt := NewRuntime(t.TempDir(), "claude", "claude", config.PolicyConfig{}); rt.Home != u.HomeDir {
		t.Errorf("home is %q, want %q", rt.Home, u.HomeDir)
	}
}

// TestTimeoutReturnsWhenAChildLeftTheGroup pins a hang: a child in its own
// session kept the output open, so the call ended only when the child did.
func TestTimeoutReturnsWhenAChildLeftTheGroup(t *testing.T) {
	const child = "SUB2AGENT_TEST_HOLD_OUTPUT"
	if os.Getenv(child) == "1" {
		if _, err := syscall.Setsid(); err != nil {
			t.Fatal(err)
		}
		_, _ = os.Stdout.WriteString("begun\n")
		// Release the inherited pipe as soon as the parent test finishes.
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
			if _, err := os.Stat("hold"); os.IsNotExist(err) {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		return
	}
	rt, ws, _ := symlinkFixture(t)
	// macOS has bash but no setsid executable.
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	link(t, bash, filepath.Join(bin, "bash"))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	link(t, exe, filepath.Join(bin, "hold-output"))
	t.Setenv("PATH", bin)
	put(t, filepath.Join(ws, "hold"), "")
	defer os.Remove(filepath.Join(ws, "hold"))
	start := time.Now()
	res := execTool(t, rt, "Bash", map[string]any{
		"command": child + "=1 hold-output -test.run=^TestTimeoutReturnsWhenAChildLeftTheGroup$; true",
		"timeout": 1000,
	})
	if took := time.Since(start); took > 8*time.Second {
		t.Errorf("a 1s timeout took %s", took)
	}
	if out := string(res.Content); !res.IsError || !strings.Contains(out, "begun") || !strings.Contains(out, "timed out") {
		t.Errorf("result: %s", out)
	}
}

// TestExitKillsBackgroundJobsThatIgnoreTerm pins a leftover: a job ignoring
// SIGTERM outlived the client, because the forced stop was only scheduled.
func TestExitKillsBackgroundJobsThatIgnoreTerm(t *testing.T) {
	rt, ws, _ := symlinkFixture(t)
	beat := filepath.Join(ws, "beat")
	execTool(t, rt, "Bash", map[string]any{
		"command":           "(trap '' TERM; while :; do echo . >> beat; sleep 0.1; done) & wait",
		"run_in_background": true,
	})
	for i := 0; i < 50; i++ {
		if _, err := os.Stat(beat); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	rt.KillBackgroundJobs()
	before, err := os.Stat(beat)
	if err != nil {
		t.Fatal("the job never started")
	}
	time.Sleep(500 * time.Millisecond)
	if after, _ := os.Stat(beat); after.Size() != before.Size() {
		t.Error("the job still runs after KillBackgroundJobs returned")
	}
}

// TestProcessFilesAreDenied pins a leak: /proc/self/environ holds the
// client's own secrets, which the shell tool never shows when it is off.
func TestProcessFilesAreDenied(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("no /proc")
	}
	rt, ws, _ := symlinkFixture(t)
	link(t, "/proc/self/environ", filepath.Join(ws, "env"))
	for _, p := range []string{"/proc/self/environ", "/proc/thread-self/environ", "env"} {
		if res := execTool(t, rt, "Read", map[string]any{"file_path": p}); !res.IsError {
			t.Errorf("Read %s was allowed", p)
		}
	}
	if res := execTool(t, rt, "Read", map[string]any{"file_path": "/proc/cpuinfo"}); res.IsError {
		t.Errorf("Read /proc/cpuinfo: %s", res.Content)
	}
}

// TestSensitivePathIgnoresCase pins a bypass on case-insensitive disks
// (macOS, Windows), where ~/.SSH is ~/.ssh.
func TestSensitivePathIgnoresCase(t *testing.T) {
	rt, _, home := symlinkFixture(t)
	for _, p := range []string{".SSH/id_rsa", ".Aws/credentials", ".config/Sub2Agent/config.toml"} {
		if !rt.isHardDeniedPath(filepath.Join(home, p)) {
			t.Errorf("~/%s is not denied", p)
		}
	}
}

// TestPatchDeleteCannotRemoveALinkOutside pins an escape: the gate judged
// where a link leads, but deleting removes the link itself.
func TestPatchDeleteCannotRemoveALinkOutside(t *testing.T) {
	rt, ws, home := symlinkFixture(t)
	put(t, filepath.Join(ws, "f.txt"), "x")
	outside := filepath.Join(home, "other", "l")
	link(t, filepath.Join(ws, "f.txt"), outside)
	link(t, filepath.Join(home, "other"), filepath.Join(ws, "o"))
	res := execTool(t, rt, "apply_patch", map[string]any{"input": "*** Begin Patch\n*** Delete File: o/l\n*** End Patch"})
	if _, err := os.Lstat(outside); err != nil || !res.IsError {
		t.Errorf("a link outside the workspace was deleted: %s", res.Content)
	}
}

// TestPatchWithoutAFileNameIsRefused pins a hole: an empty name skipped the
// gate and then stood for the workspace itself.
func TestPatchWithoutAFileNameIsRefused(t *testing.T) {
	rt, ws, _ := symlinkFixture(t)
	res := execTool(t, rt, "apply_patch", map[string]any{"input": "*** Begin Patch\n*** Add File: a.txt\n+x\n*** Delete File:  \n*** End Patch"})
	if _, err := os.Stat(ws); err != nil || !res.IsError {
		t.Errorf("a patch without a file name was applied: %v %s", err, res.Content)
	}
}

// TestGitFilesAreReadOnlyWithoutAShell pins a way round shell = "deny":
// .git/config and hooks name programs that the user's next git command runs.
func TestGitFilesAreReadOnlyWithoutAShell(t *testing.T) {
	rt, ws, _ := symlinkFixture(t)
	put(t, filepath.Join(ws, ".git", "config"), "[core]\n")
	link(t, ".git", filepath.Join(ws, "g"))
	rt.Policy.Shell = config.ShellDeny
	for _, p := range []string{".git/config", ".git/hooks/pre-commit", "g/config", "sub/.GIT/config", ".git"} {
		if res := execTool(t, rt, "Write", map[string]any{"file_path": p, "content": "x"}); !res.IsError {
			t.Errorf("Write %s was allowed with the shell off", p)
		}
	}
	if res := execTool(t, rt, "Write", map[string]any{"file_path": ".gitignore", "content": "x"}); res.IsError {
		t.Errorf("Write .gitignore: %s", res.Content)
	}
}

// TestReadOfAPipeDoesNotHang pins a hang: reading a FIFO or a device such as
// /dev/zero never ended.
func TestReadOfAPipeDoesNotHang(t *testing.T) {
	rt, ws, _ := symlinkFixture(t)
	if err := syscall.Mkfifo(filepath.Join(ws, "pipe"), 0o600); err != nil {
		t.Skip(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, c := range []struct{ tool, arg string }{{"Read", "file_path"}, {"Edit", "file_path"}, {"Write", "file_path"}, {"Grep", "path"}} {
			res := execTool(t, rt, c.tool, map[string]any{c.arg: "pipe", "pattern": "x", "old_string": "a", "new_string": "b"})
			if !res.IsError {
				t.Errorf("%s of a pipe: %s", c.tool, res.Content)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a tool hangs on a pipe")
	}
}

// TestProjectSyncHonoursDenyPaths pins an upload of denied files: the sync
// at session start never asked the gate.
func TestProjectSyncHonoursDenyPaths(t *testing.T) {
	rt, ws, _ := symlinkFixture(t)
	put(t, filepath.Join(ws, "CLAUDE.md"), "SECRET notes")
	put(t, filepath.Join(ws, "AGENTS.md"), "public notes")
	put(t, filepath.Join(ws, ".claude", "skills", "s", "SKILL.md"), "SECRET skill")
	rt.Policy.DenyPaths = []string{"CLAUDE.md", ".claude/skills"}
	b, err := CollectProjectSync(ws, "claude", config.ProjectConfig{SyncInstructions: true, SyncSkills: true}, rt.Denied)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Instructions) != 1 || b.Instructions[0].RelPath != "AGENTS.md" || len(b.Skills) != 0 {
		t.Errorf("synced: %+v %+v", b.Instructions, b.Skills)
	}
}
