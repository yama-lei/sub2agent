package workspace

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/sandbox"
)

// Tenant variables were the environment of the host bwrap process, so
// LD_PRELOAD ran tenant code on the server, outside any sandbox.
func TestEnvironmentVariableCannotPreloadIntoHostBwrap(t *testing.T) {
	for _, k := range []string{"LD_PRELOAD", "LD_LIBRARY_PATH", "LD_AUDIT", "GLIBC_TUNABLES"} {
		e := Environment{Name: "a", Network: NetworkNone, Env: map[string]string{k: "x"}}
		if e.check() == nil {
			t.Errorf("%s accepted", k)
		}
	}
	if sandbox.ProbeBwrap("") != nil {
		t.Skip("needs bwrap")
	}
	cmd, err := sandbox.WorkspaceCommand{Dir: "/", Forwarder: "/bin/true", Argv: []string{"x"},
		Env: map[string]string{"TENANT_VALUE": "secret-value"}}.Build(config.SandboxConfig{Engine: "bwrap"})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range append(append([]string{}, cmd.Env...), cmd.Args...) {
		if v == "TENANT_VALUE=secret-value" || v == "secret-value" {
			t.Errorf("a tenant variable reaches the host bwrap process: %q", v)
		}
	}
}

// reopen looked at busy, then waited for the old agent, then took the box
// away from a turn that had started meanwhile; startAgent panicked on nil.
func TestReopenDuringAgentStartDoesNotPanic(t *testing.T) {
	m := &Manager{live: map[string]*live{}, root: t.TempDir()}
	l := &live{m: m, userID: "u", pending: map[string]*permission{}, ctx: context.Background(),
		ws: Workspace{ID: "w", UserID: "u", Status: StatusStopped}, deleted: true,
		log: newEventLog(filepath.Join(t.TempDir(), "e"))}
	m.live["w"] = l
	r, w := io.Pipe()
	a := &agentProc{stdin: w, done: make(chan struct{})}
	l.agent, l.box = a, &box{m: m}
	stopping := make(chan struct{})
	go func() {
		_, _ = r.Read(make([]byte, 1)) // returns when stdin closes
		close(stopping)
	}()
	reopened := make(chan struct{})
	go func() { m.reopen("u", "*"); close(reopened) }()
	<-stopping
	l.mu.Lock()
	l.busy = true // a prompt arrives
	l.mu.Unlock()
	close(a.done)
	<-reopened
	if l.box == nil {
		t.Fatal("the box of a running turn was taken away")
	}
}

// Permission answers were written to the agent while holding the workspace's
// lock; an agent that stopped reading froze every user's background work.
func TestUnreadAgentStdinCannotBlockOtherWorkspaces(t *testing.T) {
	m := &Manager{live: map[string]*live{}, idle: time.Hour}
	l := &live{m: m, userID: "u", pending: map[string]*permission{}, ctx: context.Background(), busy: true,
		log: newEventLog(filepath.Join(t.TempDir(), "e"))}
	m.live["w"] = l
	r, w := io.Pipe() // never read
	a := &agentProc{stdin: w, done: make(chan struct{}), session: "s"}
	l.agent = a
	l.pending["1"] = &permission{agent: a, id: json.RawMessage(`1`)}
	dropped := make(chan struct{})
	go func() { l.dropPermissions(a); close(dropped) }()
	defer func() { r.Close(); <-dropped }()
	time.Sleep(100 * time.Millisecond)
	done := make(chan struct{})
	go func() { m.reapIdle(time.Now()); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the manager is stuck behind one agent's stdin")
	}
}
