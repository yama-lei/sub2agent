package tools

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// A malicious or compromised server fully controls transcript_sync frames.
// Before the fix, Subpath "../../../../.bashrc" appended attacker text to the
// user's real ~/.bashrc (found by probe, 2026-12-08).
func TestTranscriptSubpathCannotEscapeHome(t *testing.T) {
	home := t.TempDir()
	m := &TranscriptMirror{Home: home, LocalCwd: filepath.Join(home, "proj"), Agent: "claude"}
	hostile := []proto.TranscriptSyncPayload{
		{Agent: "claude", SessionID: "x", Subpath: "../../../../.bashrc"},
		{Agent: "claude", SessionID: "x", Subpath: "subagents/../../../../../.bashrc"},
		{Agent: "claude", SessionID: "x", Subpath: "/etc/passwd"},
		{Agent: "claude", SessionID: "x", Subpath: `..\..\.bashrc`},
		{Agent: "claude", SessionID: "x", Subpath: "subagents/agent-1.sh"},
		{Agent: "claude", SessionID: "../../../../.bashrc"},
		{Agent: "claude", SessionID: "--help"},
		{Agent: "../../.bashrc", SessionID: "x"},
		{Agent: "codex", SessionID: "x"}, // not this session's agent
	}
	for _, p := range hostile {
		p.Lines = []string{"echo PWNED_BY_SERVER"}
		if dst, err := m.Append(p); err == nil {
			t.Errorf("Append(%+v) wrote %s; want rejection", p, dst)
		}
	}
	err := filepath.Walk(home, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), "PWNED_BY_SERVER") {
			t.Errorf("hostile transcript line landed in %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Legitimate subagent transcripts still mirror under the session folder.
	dst, err := m.Append(proto.TranscriptSyncPayload{
		Agent: "claude", SessionID: "0b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a",
		Subpath: "subagents/agent-a1b2c3.jsonl", Lines: []string{`{"ok":true}`},
	})
	if err != nil {
		t.Fatalf("legitimate subagent transcript rejected: %v", err)
	}
	want := filepath.Join(home, ".claude", "projects")
	if !strings.HasPrefix(dst, want+string(filepath.Separator)) ||
		!strings.HasSuffix(dst, filepath.Join("0b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a", "subagents", "agent-a1b2c3.jsonl")) {
		t.Fatalf("subagent transcript mirrored to unexpected path %s", dst)
	}
}

// The codex mirror used to name the local rollout after the current second,
// so one remote session spread over a new file every second.
func TestCodexMirrorKeepsOneRolloutFile(t *testing.T) {
	home := t.TempDir()
	m := &TranscriptMirror{Home: home, LocalCwd: filepath.Join(home, "proj"), Agent: "codex"}
	sid := "019a2b3c-4d5e-7f60-8a9b-0c1d2e3f4a5b"
	var first string
	for i := 0; i < 3; i++ {
		dst, err := m.Append(proto.TranscriptSyncPayload{Agent: "codex", SessionID: sid, Offset: int64(i * len("{\"n\":1}\n")), Lines: []string{`{"n":1}`}})
		if err != nil {
			t.Fatal(err)
		}
		if first == "" {
			first = dst
		} else if dst != first {
			t.Fatalf("batch %d went to %s, first batch went to %s", i, dst, first)
		}
		if i == 0 {
			// Cross a second boundary: the old code derived the name from time.Now().
			waitNextSecond()
		}
	}
	matches, _ := filepath.Glob(filepath.Join(home, ".codex", "sessions", "*", "*", "*", "*"+sid+".jsonl"))
	if len(matches) != 1 {
		t.Fatalf("want exactly one rollout for %s, got %v", sid, matches)
	}

	// A resumed session appends to the rollout that already exists locally.
	home2 := t.TempDir()
	existing := filepath.Join(home2, ".codex", "sessions", "2026", "01", "02", "rollout-2026-01-02T03-04-05-"+sid+".jsonl")
	if err := os.MkdirAll(filepath.Dir(existing), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existing, []byte("{\"old\":1}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m2 := &TranscriptMirror{Home: home2, Agent: "codex"}
	dst, err := m2.Append(proto.TranscriptSyncPayload{Agent: "codex", SessionID: sid, Offset: int64(len("{\"old\":1}\n")), Lines: []string{`{"new":1}`}})
	if err != nil {
		t.Fatal(err)
	}
	if dst != existing {
		t.Fatalf("resumed codex session appended to %s, want existing rollout %s", dst, existing)
	}
}

func waitNextSecond() {
	now := time.Now()
	time.Sleep(now.Truncate(time.Second).Add(time.Second + 50*time.Millisecond).Sub(now))
}

// The mirror used to append every frame at the end of the local file, so a
// session continued locally and remotely interleaved two histories into one
// transcript. It now appends only where the server's copy ends.
func TestMirrorRefusesOutOfStepOffset(t *testing.T) {
	home := t.TempDir()
	m := &TranscriptMirror{Home: home, LocalCwd: filepath.Join(home, "proj"), Agent: "claude"}
	sid := "0b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a"
	frame := func(off int64, prefix string, line string) proto.TranscriptSyncPayload {
		return proto.TranscriptSyncPayload{Agent: "claude", SessionID: sid, Offset: off, PrefixSHA256: prefix, Lines: []string{line}}
	}
	dst, err := m.Append(frame(0, "", `{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	first := "{\"a\":1}\n"
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

	// Behind, ahead, and same length with other bytes: all refused.
	for _, f := range []proto.TranscriptSyncPayload{
		frame(0, "", `{"b":1}`),
		frame(int64(len(first))+3, "", `{"b":1}`),
		frame(int64(len(first)), sum("{\"x\":1}\n"), `{"b":1}`),
	} {
		if _, err := m.Append(f); !errors.Is(err, ErrTranscriptDiverged) {
			t.Errorf("Append(offset %d, prefix %.8s): %v, want diverged", f.Offset, f.PrefixSHA256, err)
		}
	}
	if b, _ := os.ReadFile(dst); string(b) != first {
		t.Fatalf("refused frames changed the file: %q", b)
	}
	if _, err := m.Append(frame(int64(len(first)), sum(first), `{"b":1}`)); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != first+"{\"b\":1}\n" {
		t.Fatalf("continued file: %q", b)
	}
}

// What the server asks for is sent up to the last complete line, with the
// whole file's hash; a local file that is not the server's prefix is skipped.
func TestUploadSendsCompleteLinesOrSkips(t *testing.T) {
	home := t.TempDir()
	m := &TranscriptMirror{Home: home, LocalCwd: filepath.Join(home, "proj"), Agent: "claude"}
	sid := "0b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a"
	dst, _ := m.NativePath("claude", sid, "")
	_ = os.MkdirAll(filepath.Dir(dst), 0o700)
	_ = os.WriteFile(dst, []byte("one\ntwo\npart"), 0o600)
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

	var got []proto.TranscriptUploadPayload
	send := func(p proto.TranscriptUploadPayload) error { got = append(got, p); return nil }
	if err := m.Upload(proto.TranscriptNeed{SessionID: sid, Offset: 4, PrefixSHA256: sum("one\n")}, send); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].Final || got[0].Skip || got[0].Offset != 4 || got[0].SHA256 != sum("one\ntwo\n") {
		t.Fatalf("upload: %+v", got)
	}
	if b, _ := base64.StdEncoding.DecodeString(got[0].DataB64); string(b) != "two\n" {
		t.Fatalf("uploaded %q", b)
	}

	for _, need := range []proto.TranscriptNeed{
		{SessionID: sid, Offset: 4, PrefixSHA256: sum("ONE\n")},      // not the server's prefix
		{SessionID: sid, Offset: 4},                                  // prefix unverifiable
		{SessionID: sid, Offset: 8, PrefixSHA256: sum("one\ntwo\n")}, // only a partial line left
		{SessionID: "1b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a"},          // no such file
	} {
		got = nil
		if err := m.Upload(need, send); err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || !got[0].Skip || got[0].DataB64 != "" {
			t.Errorf("need %+v: %+v, want one skip", need, got)
		}
	}
}

func TestLocalTranscriptsListsRecentSessionsOfThisProject(t *testing.T) {
	home := t.TempDir()
	cwd := filepath.Join(home, "proj")
	_ = os.MkdirAll(cwd, 0o755)
	dir := filepath.Join(home, ".claude", "projects", ClaudeProjectKey(cwd))
	other := filepath.Join(home, ".claude", "projects", ClaudeProjectKey(filepath.Join(home, "other")))
	old := "0b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a"
	recent := "1b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a"
	for _, f := range []string{
		filepath.Join(dir, old+".jsonl"),
		filepath.Join(dir, recent+".jsonl"),
		filepath.Join(dir, recent, "subagents", "agent-a1.jsonl"),
		filepath.Join(other, "2b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a.jsonl"),
	} {
		_ = os.MkdirAll(filepath.Dir(f), 0o700)
		_ = os.WriteFile(f, []byte("x\n"), 0o600)
	}
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(filepath.Join(dir, old+".jsonl"), past, past)

	got := LocalTranscripts(home, "claude", cwd, 1)
	if len(got) != 2 || got[0].SessionID != recent || got[1].SessionID != recent {
		t.Fatalf("limit 1: %+v", got)
	}
	got = LocalTranscripts(home, "claude", cwd, 50)
	if len(got) != 3 || got[2].SessionID != old {
		t.Fatalf("all: %+v", got)
	}
	if LocalTranscripts(home, "codex", cwd, 50) != nil {
		t.Fatal("codex has no per-project folder")
	}
}
