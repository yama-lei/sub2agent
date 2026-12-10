package server_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// writeRecorder writes a fake CLI that records its argv to argvFile (and its
// pid to argvFile+".pid") and idles. If it ever runs for a rejected hello, the
// server let the input reach a CLI.
func writeRecorder(t *testing.T, dir, name, argvFile string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	script := "#!/bin/sh\necho $$ > '" + argvFile + ".pid'\nprintf '%s\\n' \"$@\" > '" + argvFile + "'\nexec sleep 30\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// expectRejected reads the server's first frame and requires an error frame
// with the given code.
func expectRejected(t *testing.T, rc *rawConn, wantCode string) {
	t.Helper()
	env, err := rc.next(5 * time.Second)
	if err != nil {
		t.Fatalf("no reply: %v", err)
	}
	if env.Type != proto.FrameError {
		t.Fatalf("server accepted the hello: first frame %s %s", env.Type, env.Payload)
	}
	var pe struct{ Code, Message string }
	_ = json.Unmarshal(env.Payload, &pe)
	if pe.Code != wantCode {
		t.Fatalf("error code %q (%s), want %q", pe.Code, pe.Message, wantCode)
	}
}

func assertNeverRan(t *testing.T, argvFile string) {
	t.Helper()
	time.Sleep(300 * time.Millisecond)
	if b, err := os.ReadFile(argvFile); err == nil {
		t.Fatalf("CLI was started with argv:\n%s", b)
	}
}

// A resume id is placed after `codex resume` / `claude --resume`. A flag-like
// one turned into a CLI flag (here: codex's full sandbox bypass).
func TestHelloRejectsFlagLikeResumeID(t *testing.T) {
	tmp := t.TempDir()
	argv := filepath.Join(tmp, "argv.txt")
	srv := startTestServer(t, map[string]string{"codex": writeRecorder(t, tmp, "codex", argv)}, nil)

	rc := srv.dialRaw(t)
	h := validHello("codex", tmp)
	h.ResumeID = "--dangerously-bypass-approvals-and-sandbox"
	rc.send(proto.FrameHello, h)
	expectRejected(t, rc, "bad_request")
	assertNeverRan(t, argv)
}

func TestHelloRejectsInvalidFields(t *testing.T) {
	tmp := t.TempDir()
	argv := filepath.Join(tmp, "argv.txt")
	srv := startTestServer(t, map[string]string{"fakeagent": writeRecorder(t, tmp, "fakeagent", argv)}, nil)

	cases := []struct {
		name   string
		mutate func(*proto.HelloPayload)
		code   string
	}{
		{"unconfigured agent runs a binary of that name", func(h *proto.HelloPayload) { h.Agent = "sh" }, "bad_request"},
		{"agent with path", func(h *proto.HelloPayload) { h.Agent = "../../bin/sh" }, "bad_request"},
		{"empty agent", func(h *proto.HelloPayload) { h.Agent = "" }, "bad_request"},
		{"flag-like model", func(h *proto.HelloPayload) { h.Model = "--dangerously-skip-permissions" }, "bad_request"},
		{"model with space", func(h *proto.HelloPayload) { h.Model = "x --settings /tmp/evil.json" }, "bad_request"},
		{"traversal resume id", func(h *proto.HelloPayload) { h.ResumeID = "../../../../.bashrc" }, "bad_request"},
		{"flag-like session id", func(h *proto.HelloPayload) { h.SessionID = "--help" }, "bad_request"},
		{"relative cwd", func(h *proto.HelloPayload) { h.Cwd = "proj" }, "bad_request"},
		{"missing cwd", func(h *proto.HelloPayload) { h.Cwd = "" }, "bad_request"},
		{"cwd with newline", func(h *proto.HelloPayload) { h.Cwd = "/home/a\n## injected" }, "bad_request"},
		{"unknown mode", func(h *proto.HelloPayload) { h.Mode = "rpc" }, "bad_request"},
		{"acp for an agent without an ACP server", func(h *proto.HelloPayload) { h.Mode = "acp" }, "bad_request"},
		{"os with control chars", func(h *proto.HelloPayload) { h.OS = "linux\x1b]0;x\x07" }, "bad_request"},
		// A client-chosen id names a session to reattach to, never a new one.
		{"unknown session id", func(h *proto.HelloPayload) { h.SessionID = "0123456789abcdef01234567" }, "gone"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc := srv.dialRaw(t)
			h := validHello("fakeagent", tmp)
			tc.mutate(&h)
			rc.send(proto.FrameHello, h)
			expectRejected(t, rc, tc.code)
		})
	}
	assertNeverRan(t, argv)
}

// sendPrelude sends the pre-launch frames a real client sends after welcome.
func sendPrelude(rc *rawConn, upload *proto.TranscriptUploadPayload) {
	rc.send(proto.FrameSyncBundle, proto.SyncBundlePayload{})
	rc.send(proto.FrameMCPToolsSync, map[string]any{"tools": []any{}})
	if upload != nil {
		rc.send(proto.FrameTranscriptUpload, upload)
	}
}

// TestTranscriptUploadCannotEscapeSessionHome and
// TestResumedTranscriptIsNotMirroredTwice pinned the --resume upload that
// transcript sync replaced: TestUnaskedTranscriptUploadRejected and
// TestLocalTailUploadedAndArchived pin the same failures now.

// Gateway.Close while the CLI still ran raced with the process waiter:
// Shutdown read the exit state unlocked and polled cmd.ProcessState while
// cmd.Wait wrote it. Caught under -race (make test). The client disconnects
// first, as on a dropped network, so no socket teardown orders the two.
func TestShutdownWhileCLIRunsIsRaceFree(t *testing.T) {
	tmp := t.TempDir()
	argv := filepath.Join(tmp, "argv.txt")
	srv := startTestServer(t, map[string]string{"fakeagent": writeRecorder(t, tmp, "fakeagent", argv)}, nil)

	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, validHello("fakeagent", tmp))
	rc.waitFor(proto.FrameWelcome, 5*time.Second)
	sendPrelude(rc, nil)
	pid := waitPID(t, argv+".pid")
	rc.c.Close()
	time.Sleep(200 * time.Millisecond) // let the session notice and start lingering

	srv.GW.Close()
	deadline := time.Now().Add(10 * time.Second)
	for syscall.Kill(pid, 0) == nil { // until the waiter has reaped it
		if time.Now().After(deadline) {
			t.Fatalf("CLI pid %d still alive after Gateway.Close", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
}

func waitPID(t *testing.T, pidFile string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("CLI never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
