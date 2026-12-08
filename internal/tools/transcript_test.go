package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bayma888/sub2agent/internal/proto"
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
		dst, err := m.Append(proto.TranscriptSyncPayload{Agent: "codex", SessionID: sid, Lines: []string{`{"n":1}`}})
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
	dst, err := m2.Append(proto.TranscriptSyncPayload{Agent: "codex", SessionID: sid, Lines: []string{`{"new":1}`}})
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
