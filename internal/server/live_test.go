package server_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// startRawSession opens a session for agent over the real WSS gateway and
// returns the connection once the server has welcomed it.
func startRawSession(t *testing.T, srv *testServer, agent, cwd string) (*rawConn, string) {
	t.Helper()
	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, validHello(agent, cwd))
	w := rc.waitFor(proto.FrameWelcome, 10*time.Second)
	var wp proto.WelcomePayload
	if err := json.Unmarshal(w.Payload, &wp); err != nil {
		t.Fatal(err)
	}
	rc.send(proto.FrameSyncBundle, proto.SyncBundlePayload{})
	rc.send(proto.FrameMCPToolsSync, map[string]any{"tools": []any{}})
	return rc, wp.SessionID
}

func sessionRow(t *testing.T, srv *testServer, id string) controlplane.SessionRow {
	t.Helper()
	rows, _, err := srv.CP.ListSessions(context.Background(), controlplane.SessionFilter{UserID: srv.UserID, Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ID == id {
			return r
		}
	}
	return controlplane.SessionRow{}
}

func waitRow(t *testing.T, srv *testServer, id string, ok func(controlplane.SessionRow) bool) controlplane.SessionRow {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		r := sessionRow(t, srv, id)
		if ok(r) {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("session row never reached the expected state: %+v", r)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestSessionHistoryRecordsExitAndOnlyProjectBaseName pins that a session
// leaves a history row while it runs and ends it with the CLI's exit code,
// and that the row keeps the project's name, never the client's path.
func TestSessionHistoryRecordsExitAndOnlyProjectBaseName(t *testing.T) {
	tmp := t.TempDir()
	script := filepath.Join(tmp, "agent.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho READY\nread line\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := startTestServer(t, map[string]string{"fakeagent": script}, nil)
	rc, id := startRawSession(t, srv, "fakeagent", "/home/alice/secret-client/my-project")
	live := waitRow(t, srv, id, func(r controlplane.SessionRow) bool { return r.Status == "live" })
	if live.Project != "my-project" || live.Agent != "fakeagent" || live.AccountID == "" {
		t.Fatalf("live row = %+v", live)
	}
	found := false
	for _, l := range srv.GW.LiveSessions() {
		found = found || (l.ID == id && l.UserID == srv.UserID)
	}
	if !found {
		t.Fatal("the gateway does not list the running session")
	}
	rc.send(proto.FramePTYIn, map[string]string{"data_b64": "Z28K"}) // "go\n"
	rc.waitFor(proto.FrameClose, 15*time.Second)
	end := waitRow(t, srv, id, func(r controlplane.SessionRow) bool { return r.Status == "ended" })
	if end.EndReason != controlplane.EndExited || end.ExitCode == nil || *end.ExitCode != 3 || end.EndedAt == nil {
		t.Fatalf("ended row = %+v", end)
	}
}

// TestAdminTerminatesLiveSession pins that terminating a session tells the
// client why, stops the CLI, frees the account and records who ended it.
func TestAdminTerminatesLiveSession(t *testing.T) {
	tmp := t.TempDir()
	script := filepath.Join(tmp, "agent.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho READY\nexec sleep 600\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := startTestServer(t, map[string]string{"fakeagent": script}, nil)
	rc, id := startRawSession(t, srv, "fakeagent", tmp)
	waitRow(t, srv, id, func(r controlplane.SessionRow) bool { return r.Status == "live" })
	if srv.GW.TerminateSession("no-such-session") {
		t.Fatal("terminated a session that does not exist")
	}
	if !srv.GW.TerminateSession(id) {
		t.Fatal("could not terminate the live session")
	}
	gotErr := false
	for {
		env, err := rc.next(10 * time.Second)
		if err != nil {
			break // the server closed the socket
		}
		if env.Type == proto.FrameError {
			var p struct{ Code string }
			_ = json.Unmarshal(env.Payload, &p)
			gotErr = gotErr || p.Code == "terminated"
		}
		if env.Type == proto.FrameClose {
			break
		}
	}
	if !gotErr {
		t.Fatal("the client was not told the session was terminated")
	}
	end := waitRow(t, srv, id, func(r controlplane.SessionRow) bool { return r.Status == "ended" })
	if end.EndReason != controlplane.EndTerminated {
		t.Fatalf("end reason = %q", end.EndReason)
	}
	for _, l := range srv.GW.LiveSessions() {
		if l.ID == id {
			t.Fatal("a terminated session is still listed as live")
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		accs, _ := srv.CP.ListAccounts(context.Background())
		if len(accs) == 1 && accs[0].ActiveLeases == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the terminated session kept its account lease")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
