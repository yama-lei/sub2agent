package launcher

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/yama-lei/sub2agent/internal/client"
	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// term drives the launcher on a real pty: keys go in through the master
// side, and everything drawn is collected for waitFor.
type term struct {
	t    *testing.T
	ptmx *os.File
	mu   sync.Mutex
	out  bytes.Buffer
	done chan struct{}
	code int
	err  error
}

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b[()][0-9A-Za-z]|\x1b[=>]|\x1b\][^\x07]*\x07`)

func startTerm(t *testing.T, opts Options) *term {
	t.Helper()
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	_ = pty.Setsize(ptmx, &pty.Winsize{Cols: 100, Rows: 45})
	tm := &term{t: t, ptmx: ptmx, done: make(chan struct{})}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := ptmx.Read(buf)
			tm.mu.Lock()
			tm.out.Write(buf[:n])
			tm.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	opts.In, opts.Out = tty, tty
	if opts.Notices == nil {
		opts.Notices = io.Discard
	}
	if opts.Health == nil {
		opts.Health = func(context.Context, string) error { return nil }
	}
	if opts.Me == nil {
		opts.Me = func(context.Context, string, string) (*proto.MeResponse, error) { return nil, client.ErrNoAccountData }
	}
	if opts.Usage == nil {
		opts.Usage = func(context.Context, string, string, int) (*proto.UsageResponse, error) {
			return nil, client.ErrNoAccountData
		}
	}
	if opts.Quota == nil {
		opts.Quota = func(context.Context, string, string) (*proto.QuotaResponse, error) {
			return nil, client.ErrNoAccountData
		}
	}
	if opts.Cwd == "" {
		opts.Cwd = t.TempDir()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	go func() {
		defer close(tm.done)
		tm.code, tm.err = Run(ctx, opts)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-tm.done:
		case <-time.After(5 * time.Second):
			t.Error("launcher did not stop")
		}
		tty.Close()
		ptmx.Close()
	})
	return tm
}

// screen is everything drawn so far with escape sequences removed.
func (tm *term) screen() string {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return ansiRe.ReplaceAllString(tm.out.String(), "")
}

// mark forgets what was drawn so far, so waitFor sees only what comes next.
func (tm *term) mark() {
	tm.mu.Lock()
	tm.out.Reset()
	tm.mu.Unlock()
}

func (tm *term) waitFor(want string) {
	tm.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(tm.screen(), want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	tm.t.Fatalf("screen never showed %q; it shows:\n%s", want, tm.screen())
}

// press sends keys one at a time, with room for the UI to take each.
func (tm *term) press(keys ...string) {
	for _, k := range keys {
		if _, err := tm.ptmx.WriteString(k); err != nil {
			tm.t.Fatal(err)
		}
		time.Sleep(60 * time.Millisecond)
	}
}

func (tm *term) wait() {
	tm.t.Helper()
	select {
	case <-tm.done:
	case <-time.After(8 * time.Second):
		tm.t.Fatalf("launcher did not quit; screen:\n%s", tm.screen())
	}
}

const (
	keyEnter = "\r"
	keyTab   = "\t"
	keyDown  = "\x1b[B"
	keyUp    = "\x1b[A"
	keyCtrlU = "\x15"
)

func writeConfig(t *testing.T, change func(c *config.ClientConfig)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := config.UpdateClient(path, change); err != nil {
		t.Fatal(err)
	}
	return path
}

func readConfig(t *testing.T, path string) config.ClientConfig {
	t.Helper()
	c, err := config.ReadClientFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Enter on the Launch tab hands the terminal to the default agent's
// session; when it ends the launcher comes back with the outcome, and the
// session's notices are not lost when the user then quits.
func TestEnterLaunchesDefaultAgentAndLauncherReturns(t *testing.T) {
	t.Setenv("SUB2AGENT_TOKEN", "")
	t.Setenv("SUB2AGENT_SERVER", "")
	path := writeConfig(t, func(c *config.ClientConfig) {
		c.Server, c.Token, c.DefaultAgent = "https://sub.example.com", "sub_k_abcdefghijkl", "codex"
	})
	launched := make(chan Choice, 2)
	var notices bytes.Buffer
	cwd := t.TempDir()
	tm := startTerm(t, Options{
		ConfigPath: path, Cwd: cwd, Notices: &notices,
		Launch: func(_ context.Context, cfg config.ClientConfig, c Choice, n io.Writer) (int, error) {
			if cfg.Token != "sub_k_abcdefghijkl" {
				t.Errorf("session got token %q", cfg.Token)
			}
			io.WriteString(n, "remote session closed\n")
			launched <- c
			return 3, nil
		},
	})
	tm.waitFor("OpenAI Codex CLI")
	tm.waitFor("online")
	tm.mark()
	tm.press(keyEnter)
	select {
	case c := <-launched:
		if c.Agent != "codex" || c.Mode != ModePTY || c.Cwd != cwd || c.Model != "" {
			t.Fatalf("launched %+v", c)
		}
	case <-time.After(8 * time.Second):
		t.Fatalf("Enter launched nothing; screen:\n%s", tm.screen())
	}
	tm.waitFor("codex session ended (exit 3)")
	tm.press("q")
	tm.wait()
	if tm.err != nil || tm.code != 0 {
		t.Fatalf("Run = %d, %v", tm.code, tm.err)
	}
	if !strings.Contains(notices.String(), "remote session closed") {
		t.Fatalf("last session's notices lost on quit: %q", notices.String())
	}
}

// Picking another agent and a model on the Launch tab is what launches.
func TestLaunchTabPicksAgentAndModel(t *testing.T) {
	t.Setenv("SUB2AGENT_TOKEN", "")
	path := writeConfig(t, func(c *config.ClientConfig) { c.Token = "sub_k_abcdefghijkl" })
	launched := make(chan Choice, 1)
	tm := startTerm(t, Options{
		ConfigPath: path,
		Launch: func(_ context.Context, _ config.ClientConfig, c Choice, _ io.Writer) (int, error) {
			launched <- c
			return 0, nil
		},
	})
	tm.waitFor("Claude Code")
	tm.press(keyDown, keyDown, "m")
	tm.waitFor("model (empty")
	tm.press("gemini-2.5-pro", keyEnter, keyEnter)
	c := <-launched
	if c.Agent != "gemini" || c.Model != "gemini-2.5-pro" {
		t.Fatalf("launched %+v", c)
	}
	tm.waitFor("gemini session ended")
	tm.press("q")
	tm.wait()
}

// With no API key the launcher opens on Settings and refuses to launch;
// entering server and token there writes them, and launching then works.
func TestNoKeyOpensSettingsAndSetupThere(t *testing.T) {
	t.Setenv("SUB2AGENT_TOKEN", "")
	t.Setenv("SUB2AGENT_SERVER", "")
	path := filepath.Join(t.TempDir(), "config.toml")
	launched := make(chan Choice, 1)
	tm := startTerm(t, Options{
		ConfigPath: path,
		Launch: func(_ context.Context, cfg config.ClientConfig, c Choice, _ io.Writer) (int, error) {
			launched <- c
			return 0, nil
		},
	})
	tm.waitFor("No API key yet")
	tm.waitFor("default_agent")

	tm.press(keyEnter, keyCtrlU, "https://sub.example.com", keyEnter)
	tm.waitFor("saved server = https://sub.example.com")
	tm.press(keyDown, keyEnter, "sub_k_0123456789abc", keyEnter)
	tm.waitFor("saved token = sub_k_01")
	if strings.Contains(tm.screen(), "sub_k_0123456789abc") {
		t.Fatal("the whole key was drawn on screen")
	}
	c := readConfig(t, path)
	if c.Server != "https://sub.example.com" || c.Token != "sub_k_0123456789abc" {
		t.Fatalf("config after setup: server %q token %q", c.Server, c.Token)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("config mode %v, %v", st.Mode(), err)
	}
	tm.press("1", keyEnter) // tab from Settings now goes on to Usage
	if got := <-launched; got.Agent != "claude" {
		t.Fatalf("launched %+v", got)
	}
	tm.waitFor("claude session ended")
	tm.press("q")
	tm.wait()
}

// An invalid value typed in Settings is refused with the reason and the
// file is left exactly as it was (fail closed): a bad server address must
// not replace a good one.
func TestSettingsRefusesInvalidServerAndKeepsFile(t *testing.T) {
	t.Setenv("SUB2AGENT_SERVER", "")
	path := writeConfig(t, func(c *config.ClientConfig) {
		c.Server, c.Token = "https://good.example.com", "sub_k_abcdefghijkl"
	})
	before, _ := os.ReadFile(path)
	tm := startTerm(t, Options{ConfigPath: path, Launch: func(context.Context, config.ClientConfig, Choice, io.Writer) (int, error) {
		t.Error("launched")
		return 0, nil
	}})
	tm.waitFor("Claude Code")
	tm.press(keyTab, keyEnter, keyCtrlU, "ftp://evil.example", keyEnter)
	tm.waitFor("not saved")
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatalf("refused server changed the file:\n%s", after)
	}
	tm.press(keyDown, keyDown, keyDown, keyEnter, keyCtrlU, "soon", keyEnter)
	tm.waitFor("keepalive")
	tm.waitFor("not saved: keepalive")
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatalf("refused keepalive changed the file:\n%s", after)
	}
	tm.press("q")
	tm.wait()
}

// The shell policy is switched to deny from Settings and written to the file.
func TestSettingsShellDenyIsWritten(t *testing.T) {
	path := writeConfig(t, func(c *config.ClientConfig) { c.Token = "sub_k_abcdefghijkl" })
	tm := startTerm(t, Options{ConfigPath: path})
	tm.waitFor("Claude Code")
	tm.press("2", keyDown, keyDown, keyDown, keyDown, keyDown, keyEnter)
	tm.waitFor("saved shell = deny")
	if c := readConfig(t, path); c.Policy.Shell != config.ShellDeny {
		t.Fatalf("shell = %q", c.Policy.Shell)
	}
	tm.press(keyDown, keyEnter, keyCtrlU, "~/.ssh, ~/secrets ,", keyEnter)
	tm.waitFor("saved deny_paths")
	if c := readConfig(t, path); strings.Join(c.Policy.DenyPaths, "|") != "~/.ssh|~/secrets" {
		t.Fatalf("deny_paths = %q", c.Policy.DenyPaths)
	}
	tm.press("q")
	tm.wait()
}

// Cloud sync is turned on from Settings with the portal password, as
// `sub login` does: the key is saved, the password is not, and a failed
// sign-in writes nothing.
func TestSettingsSignInSavesTranscriptKey(t *testing.T) {
	t.Setenv("SUB2AGENT_TOKEN", "")
	t.Setenv("SUB2AGENT_SERVER", "")
	path := writeConfig(t, func(c *config.ClientConfig) {
		c.Server, c.Token = "https://sub.example.com", "sub_k_abcdefghijkl"
	})
	tm := startTerm(t, Options{
		ConfigPath: path,
		Login: func(_ context.Context, server, token, password string) (string, error) {
			if password != "hunter2pw" {
				return "", errors.New("wrong password")
			}
			if server != "https://sub.example.com" || token != "sub_k_abcdefghijkl" {
				t.Errorf("login got %q %q", server, token)
			}
			return "S0VLLWtleQ==", nil
		},
	})
	tm.waitFor("Claude Code")
	tm.press("2", keyUp, keyEnter, "nope", keyEnter)
	tm.waitFor("sign-in failed: wrong password")
	if c := readConfig(t, path); c.Transcript.Key != "" {
		t.Fatal("failed sign-in wrote a key")
	}
	tm.press(keyEnter, "hunter2pw", keyEnter)
	tm.waitFor("transcript key saved")
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "S0VLLWtleQ==") || strings.Contains(string(raw), "hunter2pw") {
		t.Fatalf("config after sign-in:\n%s", raw)
	}
	if strings.Contains(tm.screen(), "hunter2pw") {
		t.Fatal("password drawn on screen")
	}
	tm.press("x")
	tm.waitFor("cloud sync is off")
	if c := readConfig(t, path); c.Transcript.Key != "" {
		t.Fatal("x left the key")
	}
	tm.press("q")
	tm.wait()
}
