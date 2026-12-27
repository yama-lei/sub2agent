package server_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
)

func queuedHello(cwd string) proto.HelloPayload {
	h := validHello("claude", cwd)
	h.EnvMeta = map[string]string{"queue": "1"}
	return h
}

func errorOf(t *testing.T, rc *rawConn) string {
	t.Helper()
	env := rc.waitFor(proto.FrameError, 10*time.Second)
	var p struct{ Message string }
	if err := json.Unmarshal(env.Payload, &p); err != nil {
		t.Fatal(err)
	}
	return p.Message
}

// With every account in use a session was refused at once.
func TestSessionWaitsForAFreeAccount(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	fake := fakeClaude(t, tmp, "exec sleep 600")
	srv := startTestServer(t, map[string]string{"claude": fake}, nil)
	_, first := startRawSession(t, srv, "claude", tmp)
	startRawSession(t, srv, "claude", tmp) // the account takes two

	// An older client does not know to wait.
	old := srv.dialRaw(t)
	old.send(proto.FrameHello, validHello("claude", tmp))
	if msg := errorOf(t, old); !strings.Contains(msg, "no claude account is free") {
		t.Fatalf("the client was told %q", msg)
	}

	waiting := srv.dialRaw(t)
	waiting.send(proto.FrameHello, queuedHello(tmp))
	time.AfterFunc(1500*time.Millisecond, func() { srv.GW.TerminateSession(first, "terminated") })
	begun := time.Now()
	waiting.waitFor(proto.FrameWelcome, 15*time.Second)
	if waited := time.Since(begun); waited < time.Second {
		t.Fatalf("a third session began after %v on an account for two", waited)
	}
}

// Waiting does not help when no account could ever come free.
func TestNoAccountAtAllIsSaidAtOnce(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	srv := startTestServer(t, map[string]string{"claude": fakeClaude(t, tmp, "exec sleep 600")}, nil)
	accs, err := srv.CP.ListAccounts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range accs {
		if err := srv.CP.SetAccountStatus(t.Context(), a.ID, "disabled"); err != nil {
			t.Fatal(err)
		}
	}
	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, queuedHello(tmp))
	errorOf(t, rc)
}
