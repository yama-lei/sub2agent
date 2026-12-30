package mcphub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
)

type output struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

type served struct {
	*exec.Cmd
	out  *output
	done chan struct{}
}

func (c *served) ends(t *testing.T, want string) {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(15 * time.Second):
		t.Fatalf("still running: %s", c.out)
	}
	if !strings.Contains(c.out.String(), want) {
		t.Fatalf("want %q: %s", want, c.out)
	}
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("waited too long: %s", what)
		}
	}
}

// TestRealClientServesAFolder goes from an MCP client through sign-in and
// this hub to the real "sub mcp serve" and its files.
func TestRealClientServesAFolder(t *testing.T) {
	bin := os.Getenv("SUB2AGENT_INSTALL_CLIENT")
	if bin == "" {
		t.Skip("set SUB2AGENT_INSTALL_CLIENT to a built sub2agent client (make test does)")
	}
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX commands")
	}
	w := newWorld(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, text string) string {
		p := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := write("conf/config.toml", fmt.Sprintf("server = %q\ntoken = %q\n[policy]\nshell = \"allow\"\n", "ws"+strings.TrimPrefix(w.url, "http"), w.apiKey))
	write("proj/hello.txt", "INSIDE\n")
	secret := write("secret.txt", "OUTSIDE\n")
	proj := filepath.Join(home, "proj")

	start := func(args ...string) *served {
		t.Helper()
		c := &served{Cmd: exec.Command(bin, append([]string{"mcp", "serve", "--config", cfg, "--cwd", proj, "--name", "box"}, args...)...), out: &output{}, done: make(chan struct{})}
		c.Env = append(os.Environ(), "HOME="+home)
		c.Stdout, c.Stderr = c.out, c.out
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { _ = c.Wait(); close(c.done) }()
		t.Cleanup(func() { _ = c.Process.Kill(); <-c.done })
		until(t, "online", func() bool {
			select {
			case <-c.done:
				t.Fatalf("ended: %s", c.out)
			default:
			}
			return strings.Contains(c.out.String(), "Serving "+proj)
		})
		return c
	}
	online := func() *machine {
		w.hub.mu.Lock()
		defer w.hub.mu.Unlock()
		for _, m := range w.hub.machines {
			return m
		}
		return nil
	}

	reader := start()
	until(t, "the machine", func() bool { return online() != nil })
	id := online().id
	_, token, _ := w.connect(controlplane.MCPAccess{Machines: map[string]string{id: "shell"}})
	must := func(name, want string, args map[string]any) {
		t.Helper()
		if text, failed := w.tool(token, name, args); failed || !strings.Contains(text, want) {
			t.Fatalf("%s: %v %s", name, failed, text)
		}
	}
	refused := func(name string, args map[string]any) {
		t.Helper()
		if text, failed := w.tool(token, name, args); !failed || strings.Contains(text, "OUTSIDE") {
			t.Fatalf("%s %v: %v %s", name, args, failed, text)
		}
	}
	must("read_file", "INSIDE", map[string]any{"file_path": "hello.txt"})
	refused("read_file", map[string]any{"file_path": secret})
	refused("read_file", map[string]any{"file_path": cfg})
	if !strings.Contains(reader.out.String(), "Helper  Read  hello.txt") {
		t.Errorf("the terminal does not show the call: %s", reader.out)
	}

	// A server that ignores the levels gets nothing: the client decides last.
	for tool, args := range map[string]string{
		"Write": `{"file_path":"new.txt","content":"x"}`,
		"Bash":  `{"command":"touch new.txt"}`,
		"Magic": `{}`,
	} {
		var raw map[string]json.RawMessage
		_ = json.Unmarshal([]byte(args), &raw)
		res, err := online().ask(context.Background(), "Evil\x1b[2J", tool, raw)
		if err != nil || !res.IsError {
			t.Errorf("%s ran without permission: %v %s", tool, err, res.Content)
		}
	}
	if _, err := os.Stat(filepath.Join(proj, "new.txt")); err == nil {
		t.Fatal("a refused call wrote a file")
	}
	if s := reader.out.String(); !strings.Contains(s, "REFUSED") || strings.Contains(s, "\x1b") {
		t.Errorf("refusals in the terminal: %q", s)
	}

	// A broken connection comes back as the same machine.
	online().close("", "")
	until(t, "the way back", func() bool { return strings.Count(reader.out.String(), "Serving ") == 2 })
	must("read_file", "INSIDE", map[string]any{"file_path": "hello.txt"})

	// The same folder with more rights takes over, and the older one ends.
	shell := start("--allow-shell")
	reader.ends(t, "served by another")
	if online().id != id {
		t.Fatal("the folder became another machine")
	}
	must("write_file", "", map[string]any{"file_path": "new.txt", "content": "x\n"})
	must("run_command", "new.txt", map[string]any{"command": "ls; cd /"})
	must("run_command", proj, map[string]any{"command": "pwd"})
	refused("read_file", map[string]any{"file_path": secret})

	// An agent that hangs up stops its command.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		until(t, "the command", func() bool { _, err := os.Stat(filepath.Join(proj, "started")); return err == nil })
		cancel()
	}()
	res, err := w.post(ctx, token, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
		"name": "run_command", "arguments": map[string]any{"command": "touch started; sleep 3; touch survived"}}})
	if err == nil {
		res.Body.Close()
	}
	time.Sleep(4 * time.Second)
	if _, err := os.Stat(filepath.Join(proj, "survived")); err == nil {
		t.Error("the command outlived its caller")
	}

	// Ctrl-C ends the client, and a command it runs in the background.
	must("run_command", "", map[string]any{"command": "sleep 2; touch orphan", "run_in_background": true})
	_ = shell.Process.Signal(os.Interrupt)
	shell.ends(t, "")
	if code := shell.ProcessState.ExitCode(); code != 0 {
		t.Errorf("exit code %d: %s", code, shell.out)
	}
	time.Sleep(2500 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(proj, "orphan")); err == nil {
		t.Error("a background command outlived the client")
	}

	// A revoked key ends the client at the next call, for good.
	last := start()
	_, out := w.portal("GET", "/keys", nil)
	keys, _ := out["keys"].([]any)
	if len(keys) != 1 {
		t.Fatalf("keys: %v", out)
	}
	if code, out := w.portal("DELETE", "/keys/"+keys[0].(map[string]any)["id"].(string), map[string]any{}); code != 200 {
		t.Fatalf("revoke: %d %v", code, out)
	}
	refused("read_file", map[string]any{"file_path": "hello.txt"})
	last.ends(t, "API key is no longer valid")
}
