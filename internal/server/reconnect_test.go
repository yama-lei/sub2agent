package server_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
	client "github.com/yama-lei/sub2agent/internal/testsupport/peer"
)

// syncBuffer is an io.Writer the test can read while client.Run writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func waitOutput(t *testing.T, out *syncBuffer, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !strings.Contains(out.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("no %q in output within %s:\n%q", want, timeout, out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// freezeProxy is a loopback TCP relay standing in for a tunnel (Cloudflare,
// frp). Freeze turns every open connection into a black hole: the sockets stay
// open but nothing passes, as when a tunnel drops a long-lived connection
// without a FIN. Connections made after Freeze pass normally.
type freezeProxy struct {
	ln     net.Listener
	mu     sync.Mutex
	frozen []*atomic.Bool
}

func startFreezeProxy(t *testing.T, target string) *freezeProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &freezeProxy{ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			f := &atomic.Bool{}
			p.mu.Lock()
			p.frozen = append(p.frozen, f)
			p.mu.Unlock()
			t.Cleanup(func() { c.Close(); up.Close() })
			go pipeUnlessFrozen(up, c, f)
			go pipeUnlessFrozen(c, up, f)
		}
	}()
	return p
}

func pipeUnlessFrozen(dst io.Writer, src io.Reader, frozen *atomic.Bool) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 && !frozen.Load() {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *freezeProxy) FreezeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, f := range p.frozen {
		f.Store(true)
	}
}

func (p *freezeProxy) URL() string { return "ws://" + p.ln.Addr().String() + "/v1/session" }

// TestFrozenTunnelReconnectsAndReplaysOutput pins the hang reported on
// 2026-12-09: a session through a Cloudflare tunnel went silent and `sub`
// either sat on a dead socket or returned to the shell with exit 0. sub must
// notice a connection that stops carrying anything, reattach to the same
// session, get the output printed while it was cut off exactly once, and keep
// typing into the same remote process.
func TestFrozenTunnelReconnectsAndReplaysOutput(t *testing.T) {
	tmp := t.TempDir()
	marker := filepath.Join(tmp, "go-on")
	script := filepath.Join(tmp, "agent.py")
	if err := os.WriteFile(script, []byte(`#!/usr/bin/env python3
import os, sys, time
print("BEFORE", flush=True)
while not os.path.exists("`+marker+`"):
    time.sleep(0.02)
print("DURING-CUT", flush=True)
line = sys.stdin.readline().strip()
print("AFTER:" + line, flush=True)
sys.exit(7)
`), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := startTestServer(t, map[string]string{"fakeagent": script}, func(c *config.ServerConfig) {
		c.Keepalive = "100ms"
	})
	proxy := startFreezeProxy(t, strings.TrimPrefix(strings.TrimSuffix(srv.URL, "/v1/session"), "ws://"))

	cfg := config.DefaultClient()
	cfg.Server = proxy.URL()
	cfg.Token = srv.Key
	cfg.Keepalive = "100ms"

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	out := &syncBuffer{}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		code, err := client.Run(ctx, cfg, client.RunOptions{
			Agent: "fakeagent", Cwd: tmp, In: pr, Out: out, Notices: io.Discard,
		})
		done <- result{code, err}
	}()

	waitOutput(t, out, "BEFORE", 30*time.Second)
	proxy.FreezeAll()
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		t.Fatalf("sub gave up on the session after the tunnel froze: code=%d err=%v\n%q", r.code, r.err, out.String())
	case <-time.After(200 * time.Millisecond):
	}
	waitOutput(t, out, "DURING-CUT", 30*time.Second)
	if _, err := pw.Write([]byte("typed-after-reconnect\r")); err != nil {
		t.Fatal(err)
	}
	var r result
	select {
	case r = <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("session did not finish after reconnect:\n%q", out.String())
	}
	if r.err != nil || r.code != 7 {
		t.Fatalf("want exit 7 from the remote process, got code=%d err=%v\n%q", r.code, r.err, out.String())
	}
	if !strings.Contains(out.String(), "AFTER:typed-after-reconnect") {
		t.Fatalf("keys typed after the reconnect did not reach the remote process:\n%q", out.String())
	}
	if n := strings.Count(out.String(), "DURING-CUT"); n != 1 {
		t.Fatalf("output printed while cut off appeared %d times, want once:\n%q", n, out.String())
	}
}

// TestGatewayPingsIdleClient pins the other half of the same report: an idle
// session sent nothing at all, so a tunnel or NAT in between timed it out.
// The gateway must ping an attached client on its own.
func TestGatewayPingsIdleClient(t *testing.T) {
	tmp := t.TempDir()
	script := filepath.Join(tmp, "idle.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := startTestServer(t, map[string]string{"fakeagent": script}, func(c *config.ServerConfig) {
		c.Keepalive = "100ms"
	})
	rc := srv.dialRaw(t)
	pinged := make(chan struct{}, 1)
	rc.c.SetPingHandler(func(string) error {
		select {
		case pinged <- struct{}{}:
		default:
		}
		return nil
	})
	rc.send(proto.FrameHello, validHello("fakeagent", tmp))
	rc.waitFor(proto.FrameWelcome, 5*time.Second)
	sendPrelude(rc, nil)
	go func() {
		for {
			if _, err := rc.next(5 * time.Second); err != nil {
				return
			}
		}
	}()
	select {
	case <-pinged:
	case <-time.After(3 * time.Second):
		t.Fatal("gateway sent no ping to an idle attached client")
	}
}

// TestExitResetsTerminalModes pins the garbage left in the shell on
// 2026-12-09 ("9;5u9;5u..."): Claude Code had turned on the kitty keyboard
// protocol and bracketed paste, sub put the tty back to cooked mode only, and
// the shell got every key as a CSI u sequence. sub must turn those modes off
// on its way out.
func TestExitResetsTerminalModes(t *testing.T) {
	tmp := t.TempDir()
	script := filepath.Join(tmp, "modes.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '\\033[>1u\\033[?2004h\\033[?1049hMODES-ON\\n'\nsleep 0.3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := startTestServer(t, map[string]string{"fakeagent": script}, nil)
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer ptmx.Close()
	defer tty.Close()
	go io.Copy(io.Discard, ptmx)

	cfg := config.DefaultClient()
	cfg.Server = srv.URL
	cfg.Token = srv.Key
	out := &syncBuffer{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := client.Run(ctx, cfg, client.RunOptions{
		Agent: "fakeagent", Cwd: tmp, In: tty, Out: out, Notices: io.Discard,
	}); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	i := strings.LastIndex(got, "MODES-ON")
	if i < 0 {
		t.Fatalf("remote output missing:\n%q", got)
	}
	tail := got[i:]
	for _, want := range []string{"\x1b[<u", "\x1b[?2004l", "\x1b[?1049l", "\x1b[?25h"} {
		if !strings.Contains(tail, want) {
			t.Errorf("after exit, %q was not reset; output tail %q", want, tail)
		}
	}
}

// The exit-time reset always sent "leave alternate screen"; a terminal that
// was never on it restores a cursor nobody saved and jumps. Leave it only
// when the agent entered it.
func TestResetLeavesAltScreenOnlyIfAgentEnteredIt(t *testing.T) {
	tmp := t.TempDir()
	script := filepath.Join(tmp, "plain.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf 'PLAIN-OUT\\n'\nsleep 0.3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := startTestServer(t, map[string]string{"fakeagent": script}, nil)
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer ptmx.Close()
	defer tty.Close()
	go io.Copy(io.Discard, ptmx)

	cfg := config.DefaultClient()
	cfg.Server = srv.URL
	cfg.Token = srv.Key
	out := &syncBuffer{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := client.Run(ctx, cfg, client.RunOptions{
		Agent: "fakeagent", Cwd: tmp, In: tty, Out: out, Notices: io.Discard,
	}); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "PLAIN-OUT") || !strings.Contains(got, "\x1b[?2004l") {
		t.Fatalf("session output or reset missing:\n%q", got)
	}
	if strings.Contains(got, "\x1b[?1049l") {
		t.Errorf("left the alternate screen the agent never entered:\n%q", got)
	}
}

// TestGivingUpAfterADroppedConnectionDoesNotPanic pins a crash seen as a
// flaky TestRefreshedTokenSurvivesSession: when the connection dropped, sub
// unpublished it, then returned without reconnecting (cancelled, or the
// session was gone), and the deferred unpublish closed the keepalive channel
// a second time: "panic: close of closed channel".
func TestGivingUpAfterADroppedConnectionDoesNotPanic(t *testing.T) {
	tmp := t.TempDir()
	script := filepath.Join(tmp, "agent.py")
	if err := os.WriteFile(script, []byte("#!/usr/bin/env python3\nimport time\nprint('UP', flush=True)\ntime.sleep(30)\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := startTestServer(t, map[string]string{"fakeagent": script}, func(c *config.ServerConfig) {
		c.Keepalive = "100ms"
	})
	proxy := startFreezeProxy(t, strings.TrimPrefix(strings.TrimSuffix(srv.URL, "/v1/session"), "ws://"))

	cfg := config.DefaultClient()
	cfg.Server = proxy.URL()
	cfg.Token = srv.Key
	cfg.Keepalive = "100ms"

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	out := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := client.Run(ctx, cfg, client.RunOptions{
			Agent: "fakeagent", Cwd: tmp, In: pr, Out: out, Notices: io.Discard,
		})
		done <- err
	}()

	waitOutput(t, out, "UP", 30*time.Second)
	proxy.FreezeAll()
	proxy.ln.Close()                   // and no way back: every reconnect fails
	time.Sleep(600 * time.Millisecond) // well past the keepalive: sub is reconnecting
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("sub did not stop after being cancelled while disconnected")
	}
}
