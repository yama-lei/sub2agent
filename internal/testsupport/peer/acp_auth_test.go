package peer

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
)

// acpPeer drives RunACP the way an editor does, over real pipes.
type acpPeer struct {
	t     *testing.T
	in    *io.PipeWriter
	lines *bufio.Scanner
	done  chan error
}

func startACP(t *testing.T, cfg config.ClientConfig, opts ACPOptions) *acpPeer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	edIn, toAgent := io.Pipe()
	fromAgent, edOut := io.Pipe()
	opts.In, opts.Out, opts.Log = edIn, edOut, io.Discard
	if opts.Cwd == "" {
		opts.Cwd = t.TempDir()
	}
	p := &acpPeer{t: t, in: toAgent, done: make(chan error, 1)}
	go func() {
		p.done <- RunACP(ctx, cfg, opts)
		edOut.Close()
	}()
	p.lines = bufio.NewScanner(fromAgent)
	p.lines.Buffer(nil, 1<<20)
	t.Cleanup(func() { toAgent.Close() })
	return p
}

func (p *acpPeer) send(s string) {
	p.t.Helper()
	if _, err := io.WriteString(p.in, s+"\n"); err != nil {
		p.t.Fatalf("send: %v", err)
	}
}

// reply waits for the response with the given numeric id.
func (p *acpPeer) reply(id int) map[string]any {
	p.t.Helper()
	for p.lines.Scan() {
		var m map[string]any
		if err := json.Unmarshal(p.lines.Bytes(), &m); err != nil {
			p.t.Fatalf("editor got non-JSON %q", p.lines.Text())
		}
		if v, ok := m["id"].(float64); ok && int(v) == id && m["method"] == nil {
			return m
		}
	}
	select {
	case err := <-p.done:
		p.t.Fatalf("RunACP ended before replying to %d: %v", id, err)
	default:
	}
	p.t.Fatalf("no reply to %d", id)
	return nil
}

func authMethods(t *testing.T, res map[string]any) []map[string]any {
	t.Helper()
	r, ok := res["result"].(map[string]any)
	if !ok {
		t.Fatalf("initialize failed: %v", res)
	}
	list, _ := r["authMethods"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, v := range list {
		out = append(out, v.(map[string]any))
	}
	return out
}

func findMethod(ms []map[string]any, id string) map[string]any {
	for _, m := range ms {
		if m["id"] == id {
			return m
		}
	}
	return nil
}

const initTerminal = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{"auth":{"terminal":true}}}}`
const initPlain = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`

// TestACPInitializeWithoutToken pins the §13.7 failure: on a fresh machine
// `sub acp` exited before reading initialize, so an editor
// could not offer sign-in.
func TestACPInitializeWithoutToken(t *testing.T) {
	p := startACP(t, config.DefaultClient(), ACPOptions{Agent: "claude", ConfigPath: filepath.Join(t.TempDir(), "config.toml")})
	p.send(initTerminal)
	res := p.reply(1)
	m := findMethod(authMethods(t, res), LoginMethodID)
	if m == nil {
		t.Fatalf("no %s auth method in %v", LoginMethodID, res)
	}
	if m["type"] != "terminal" {
		t.Fatalf("a terminal-capable client should get the terminal method, got %v", m)
	}
	args, _ := m["args"].([]any)
	if len(args) != 1 || args[0] != LoginFlag {
		t.Fatalf("terminal login args = %v, want [%s]", args, LoginFlag)
	}
	if pv := res["result"].(map[string]any)["protocolVersion"]; pv != float64(1) {
		t.Fatalf("protocolVersion = %v", pv)
	}
}

// TestACPAuthMethodsListedOnFreshConfig: a client that cannot run a
// terminal command still gets a method, and authenticating with it explains
// how to set up instead of pretending to succeed.
func TestACPAuthMethodsListedOnFreshConfig(t *testing.T) {
	p := startACP(t, config.DefaultClient(), ACPOptions{Agent: "claude", ConfigPath: filepath.Join(t.TempDir(), "config.toml")})
	p.send(initPlain)
	m := findMethod(authMethods(t, p.reply(1)), LoginMethodID)
	if m == nil || m["type"] == "terminal" {
		t.Fatalf("want a non-terminal %s method, got %v", LoginMethodID, m)
	}
	p.send(`{"jsonrpc":"2.0","id":2,"method":"authenticate","params":{"methodId":"` + LoginMethodID + `"}}`)
	res := p.reply(2)
	e, _ := res["error"].(map[string]any)
	if e == nil || e["code"] != float64(CodeAuthRequired) || !strings.Contains(e["message"].(string), "sub init") {
		t.Fatalf("authenticate without a key should be auth-required with a setup hint, got %v", res)
	}
}

// TestACPSessionNewWithoutTokenNeedsAuth: protected work reports
// authentication required, and the connection stays open for a retry.
func TestACPSessionNewWithoutTokenNeedsAuth(t *testing.T) {
	p := startACP(t, config.DefaultClient(), ACPOptions{Agent: "claude", ConfigPath: filepath.Join(t.TempDir(), "config.toml")})
	p.send(initPlain)
	p.reply(1)
	for id := 2; id <= 3; id++ {
		p.send(`{"jsonrpc":"2.0","id":` + string(rune('0'+id)) + `,"method":"session/new","params":{"cwd":"/tmp","mcpServers":[]}}`)
		e, _ := p.reply(id)["error"].(map[string]any)
		if e == nil || e["code"] != float64(CodeAuthRequired) {
			t.Fatalf("session/new %d: want auth required, got %v", id, e)
		}
	}
}

// TestACPSignInThenRetryReloadsConfig: after the terminal login writes a
// key, a retried session/new in the same `sub acp` process reads the new
// config instead of the one it started with.
func TestACPSignInThenRetryReloadsConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	var reloaded atomic.Int32
	p := startACP(t, config.DefaultClient(), ACPOptions{Agent: "claude", ConfigPath: path, Reload: func() (config.ClientConfig, error) {
		reloaded.Add(1)
		return config.LoadClient(path)
	}})
	p.send(initTerminal)
	p.reply(1)
	p.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","mcpServers":[]}}`)
	p.reply(2)
	if reloaded.Load() == 0 {
		t.Fatal("session/new without a key should re-read the config before refusing")
	}
}
