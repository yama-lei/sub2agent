package usage

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func appendFile(t *testing.T, path, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func sum(recs []Record) Record {
	var t Record
	for _, r := range recs {
		t.Model = r.Model
		t.Input += r.Input
		t.Output += r.Output
		t.CacheRead += r.CacheRead
		t.CacheWrite += r.CacheWrite
	}
	return t
}

const claudeMsg = `{"type":"assistant","requestId":"req_1","message":{"id":"msg_1","model":"claude-opus-5-5","usage":{"input_tokens":2,"cache_creation_input_tokens":100,"cache_read_input_tokens":9000,"output_tokens":%d}}}` + "\n"

// Claude Code writes a message once per content block, each entry with
// the message's usage: the message is counted once, at its final size.
func TestClaudeMessageWrittenPerBlockIsCountedOnce(t *testing.T) {
	home := t.TempDir()
	tr := filepath.Join(home, ".claude", "projects", "-w", "s1.jsonl")
	m := New("claude", home)
	m.Skip()
	appendFile(t, tr, `{"type":"user","message":{"role":"user","content":"hi"}}`+"\n")
	appendFile(t, tr, sprintf(claudeMsg, 5))
	appendFile(t, tr, sprintf(claudeMsg, 5))
	recs, _ := m.Pass()
	appendFile(t, tr, sprintf(claudeMsg, 40))
	appendFile(t, tr, `{"type":"assistant","message":{"id":"msg_x","model":"<synthetic>","usage":{"input_tokens":0,"output_tokens":0}}}`+"\n")
	appendFile(t, tr, `{"type":"assistant","message":{"id":"msg_2"`) // half-written
	more, _ := m.Pass()
	got := sum(append(recs, more...))
	want := Record{Model: "claude-opus-5-5", Input: 2, Output: 40, CacheRead: 9000, CacheWrite: 100}
	if got != want {
		t.Fatalf("counted %+v, want %+v", got, want)
	}
	// A subagent's transcript is metered too.
	appendFile(t, filepath.Join(home, ".claude", "projects", "-w", "s1", "subagents", "agent-a.jsonl"),
		`{"type":"assistant","requestId":"req_9","message":{"id":"msg_9","model":"claude-haiku-5-5","usage":{"input_tokens":7,"output_tokens":3}}}`+"\n")
	recs, _ = m.Pass()
	if len(recs) != 1 || recs[0].Model != "claude-haiku-5-5" || recs[0].Input != 7 {
		t.Fatalf("subagent: %+v", recs)
	}
}

// A transcript mounted for a resume was paid for in an earlier session,
// and a fork that copies its messages into a new file adds nothing.
func TestResumedTranscriptIsNotCountedAgain(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".claude", "projects", "-w")
	appendFile(t, filepath.Join(dir, "old.jsonl"), sprintf(claudeMsg, 40))
	m := New("claude", home)
	m.Skip()
	appendFile(t, filepath.Join(dir, "fork.jsonl"), sprintf(claudeMsg, 40))
	if recs, _ := m.Pass(); len(recs) != 0 {
		t.Fatalf("old message counted again: %+v", recs)
	}
}

func TestCodexRolloutTotalsAndRateLimits(t *testing.T) {
	home := t.TempDir()
	r := filepath.Join(home, ".codex", "sessions", "2026", "12", "10", "rollout-x.jsonl")
	m := New("codex", home)
	m.Skip()
	appendFile(t, r, `{"type":"turn_context","payload":{"model":"gpt-6-luna"}}`+"\n")
	tc := `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"cache_write_input_tokens":%d,"output_tokens":%d}},"rate_limits":{"limit_id":"codex","primary":{"used_percent":%v,"window_minutes":300,"resets_at":1795017215},"secondary":{"used_percent":3,"window_minutes":10080,"resets_at":null}}}}` + "\n"
	appendFile(t, r, sprintf(tc, 1000, 800, 50, 30, 10.0))
	appendFile(t, r, sprintf(tc, 1000, 800, 50, 30, 10.0)) // repeated event
	appendFile(t, r, sprintf(tc, 3000, 2500, 60, 90, 12.5))
	recs, quota := m.Pass()
	got := sum(recs)
	want := Record{Model: "gpt-6-luna", Input: 3000 - 2500 - 60, Output: 90, CacheRead: 2500, CacheWrite: 60}
	if got != want {
		t.Fatalf("counted %+v, want %+v", got, want)
	}
	if len(quota) != 2 || quota[0].Name != "5h" || quota[0].UsedPercent != 12.5 || quota[0].ResetsAt != 1795017215 ||
		quota[1].Name != "weekly" || quota[1].ResetsAt != 0 {
		t.Fatalf("quota = %+v", quota)
	}
	// An event with no limits leaves the last reading alone.
	appendFile(t, r, `{"type":"event_msg","payload":{"type":"token_count","info":null,"rate_limits":{"limit_id":"codex","primary":null,"secondary":null}}}`+"\n")
	if recs, quota := m.Pass(); len(recs) != 0 || len(quota) != 0 {
		t.Fatalf("empty event: %+v %+v", recs, quota)
	}
}

func TestAgyStepsCountedOnceWhenDone(t *testing.T) {
	home := t.TempDir()
	tr := filepath.Join(home, ".gemini", "antigravity-cli", "brain", "c1", ".system_generated", "logs", "transcript_full.jsonl")
	m := New("agy", home)
	m.Skip()
	appendFile(t, tr, `{"step_index":0,"source":"USER","type":"USER_INPUT","status":"DONE","content":"hi"}`+"\n")
	appendFile(t, tr, `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"RUNNING","model":"claude-opus-5-5-medium","input_tokens":1,"output_tokens":1,"cache_read_tokens":0}`+"\n")
	appendFile(t, tr, `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","model":"claude-opus-5-5-medium","input_tokens":16403,"output_tokens":283,"cache_read_tokens":8688}`+"\n")
	appendFile(t, tr, `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","model":"claude-opus-5-5-medium","input_tokens":16403,"output_tokens":283,"cache_read_tokens":8688}`+"\n")
	recs, _ := m.Pass()
	if len(recs) != 1 || recs[0] != (Record{Model: "claude-opus-5-5-medium", Input: 16403, Output: 283, CacheRead: 8688}) {
		t.Fatalf("agy: %+v", recs)
	}
}

func sprintf(format string, a ...any) string { return fmt.Sprintf(format, a...) }

// Turns a background transcript upload appends to a mounted file ran on the
// user's machine: the session must not be billed for them, while what the
// CLI writes around them still is.
func TestBackgroundUploadedTurnsAreNotCounted(t *testing.T) {
	home := t.TempDir()
	tr := filepath.Join(home, ".claude", "projects", "-w", "s1.jsonl")
	appendFile(t, tr, `{"type":"user","message":{"role":"user","content":"hi"}}`+"\n")
	m := New("claude", home)
	m.Skip()
	uploaded := `{"type":"assistant","requestId":"req_up","message":{"id":"msg_up","model":"claude-opus-5-5","usage":{"input_tokens":7,"output_tokens":900}}}` + "\n"
	ok := m.Exclude(tr, func() ([]byte, error) {
		appendFile(t, tr, uploaded)
		return []byte(uploaded), nil
	})
	if !ok {
		t.Fatal("Exclude refused a file the meter is at the end of")
	}
	appendFile(t, tr, sprintf(claudeMsg, 5))
	recs, _ := m.Pass()
	want := Record{Model: "claude-opus-5-5", Input: 2, Output: 5, CacheRead: 9000, CacheWrite: 100}
	if got := sum(recs); got != want {
		t.Fatalf("counted %+v, want only the CLI's own turn %+v", got, want)
	}
	// A fork repeating the uploaded message is not counted either.
	appendFile(t, filepath.Join(home, ".claude", "projects", "-w", "s2.jsonl"), uploaded)
	if recs, _ := m.Pass(); sum(recs).Output != 0 {
		t.Fatalf("fork of an uploaded turn counted: %+v", sum(recs))
	}
	// The CLI wrote half a line: Exclude must not interleave with it.
	appendFile(t, tr, `{"type":"assistant","message":{"id":"msg_3"`)
	if m.Exclude(tr, func() ([]byte, error) { t.Fatal("wrote mid-line"); return nil, nil }) {
		t.Fatal("Exclude accepted a file the meter has not read to the end")
	}
}

func TestNativeAssistantUsageExcludesMountedHistory(t *testing.T) {
	for _, agent := range []string{"pi", "omp"} {
		home := t.TempDir()
		dir := filepath.Join(home, "."+agent, "agent", "sessions", "--project--")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "session.jsonl")
		line := `{"type":"message","message":{"role":"assistant","model":"test","usage":{"input":14,"output":8,"cacheRead":2,"cacheWrite":3}}}` + "\n"
		if err := os.WriteFile(path, []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
		meter := New(agent, home)
		meter.Skip()
		if err := os.WriteFile(path, []byte(line+line), 0600); err != nil {
			t.Fatal(err)
		}
		records, _ := meter.Pass()
		if len(records) != 1 || records[0] != (Record{Model: "test", Input: 14, Output: 8, CacheRead: 2, CacheWrite: 3}) {
			t.Fatalf("%s: %+v", agent, records)
		}
	}
}

// A real opencode database is in WAL mode, still open for writing.
func TestOpencodeUsageIsCountedOnceWhileItsDatabaseIsOpen(t *testing.T) {
	home := filepath.Join(t.TempDir(), "a b?#%41") // must not end the path
	dir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	meter := New("opencode", home)
	if recs, _ := meter.Pass(); recs != nil {
		t.Fatalf("no database: %+v", recs)
	}
	t.Chdir(dir)
	db, err := sql.Open("sqlite", "opencode.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`PRAGMA journal_mode=WAL`)
	exec(`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT)`)
	message := func(in, out, reasoning int) string {
		return fmt.Sprintf(`{"role":"assistant","modelID":"gpt-x","tokens":{"input":%d,"output":%d,"reasoning":%d,"cache":{"read":7,"write":1}}}`, in, out, reasoning)
	}
	exec(`INSERT INTO message VALUES ('m1','s',1,10,?),('u','s',1,10,'{"role":"user"}')`, message(100, 20, 5))
	want := func(records ...Record) {
		t.Helper()
		got, _ := meter.Pass()
		if !slices.Equal(got, records) {
			t.Fatalf("got %+v, want %+v", got, records)
		}
	}
	want(Record{Model: "gpt-x", Input: 100, Output: 25, CacheRead: 7, CacheWrite: 1})
	want()
	exec(`INSERT INTO message VALUES ('m2','s',10,10,?)`, message(1, 1, 0))
	exec(`UPDATE message SET time_updated=11, data=? WHERE id='m1'`, message(150, 20, 5))
	want(Record{Model: "gpt-x", Input: 1, Output: 1, CacheRead: 7, CacheWrite: 1}, Record{Continued: true, Model: "gpt-x", Input: 50})
	// The last pass comes after the process has ended.
	exec(`INSERT INTO message VALUES ('m3','s',12,12,?)`, message(2, 0, 0))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	want(Record{Model: "gpt-x", Input: 2, CacheRead: 7, CacheWrite: 1})
}
