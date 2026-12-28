// Package usage meters what a session's CLI spent from the files the CLI
// writes itself: claude's transcripts (message.usage), codex's rollouts
// (token_count events, which also carry the account's rate limits),
// agy's transcript_full.jsonl (per-step tokens) and opencode's database. Nothing sits in the CLI's
// network path, so a new CLI version cannot silently turn metering off the
// way an injected hook can.
package usage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// Record is the tokens of one model request. Input is the uncached input.
// Continued marks more tokens of a request an earlier record counted (a
// claude message whose usage grew as it streamed): not another turn.
type Record struct {
	Continued  bool
	Model      string
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
}

func (r Record) zero() bool {
	return r.Input == 0 && r.Output == 0 && r.CacheRead == 0 && r.CacheWrite == 0
}

const (
	readChunk = 8 << 20
	maxLine   = 64 << 20
	// maxSeen bounds the claude message keys remembered for deduplication.
	maxSeen = 50000
)

type file struct {
	off  int64
	dead bool
	// codex
	model string
	total codexTokens
	// agy
	steps map[int]bool
}

// Meter follows the usage files under one account home.
type Meter struct {
	agent, home string

	mu    sync.Mutex
	files map[string]*file
	seen  map[string]Record // claude, opencode: message key -> tokens counted so far
	order []string
	since int64 // opencode: when the newest message read was changed
}

// New meters agent's files under home.
func New(agent, home string) *Meter {
	return &Meter{agent: agent, home: home, files: map[string]*file{}, seen: map[string]Record{}}
}

// Skip takes everything on disk now as already counted: the transcripts
// mounted for a resume were paid for in an earlier session. A claude
// message they hold that a new file repeats (a fork) is not counted again.
func (m *Meter) Skip() { m.Pass() }

// Exclude appends lines the CLI did not write to a file the meter follows,
// with write, and takes them as already counted: a background transcript
// upload adds turns that were paid for elsewhere. The file must be exactly
// where the meter has read to; otherwise nothing is written and Exclude
// returns false.
func (m *Meter) Exclude(path string, write func() ([]byte, error)) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := m.files[path]
	if f == nil || f.dead {
		return false
	}
	if st, err := os.Stat(path); err != nil || st.Size() != f.off {
		return false
	}
	data, err := write()
	if err != nil {
		return false
	}
	f.off += int64(len(data))
	if m.agent == "claude" {
		for _, line := range bytes.Split(data, []byte{'\n'}) {
			m.claudeLine(line) // remembered, so a fork repeating them is not counted
		}
	}
	return true
}

// Pass reads what the CLI appended since the last pass, whole lines only.
// quota is the newest rate-limit reading among them (codex), nil if none.
func (m *Meter) Pass() (recs []Record, quota []proto.QuotaWindow) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.agent == "opencode" {
		return m.opencodePass(), nil
	}
	paths := m.paths()
	sort.Strings(paths)
	for _, p := range paths {
		f := m.files[p]
		if f == nil {
			f = &file{steps: map[int]bool{}}
			m.files[p] = f
		}
		if f.dead {
			continue
		}
		data, err := readFrom(p, f.off, readChunk)
		if err != nil {
			continue
		}
		lines := complete(data)
		if lines == nil && len(data) == readChunk {
			data, _ = readFrom(p, f.off, maxLine)
			if lines = complete(data); lines == nil && len(data) == maxLine {
				f.dead = true
				continue
			}
		}
		f.off += int64(len(lines))
		for _, line := range bytes.Split(lines, []byte{'\n'}) {
			if len(line) == 0 {
				continue
			}
			var r Record
			var ok bool
			switch m.agent {
			case "claude":
				r, ok = m.claudeLine(line)
			case "codex":
				var q []proto.QuotaWindow
				r, q, ok = f.codexLine(line)
				if q != nil {
					quota = q
				}
			case "pi", "omp":
				r, ok = piUsage(line)
			case "agy":
				r, ok = f.agyLine(line)
			}
			if ok && !r.zero() {
				recs = append(recs, r)
			}
		}
	}
	return recs, quota
}

func (m *Meter) paths() []string {
	var globs []string
	switch m.agent {
	case "claude":
		pr := filepath.Join(m.home, ".claude", "projects")
		globs = []string{filepath.Join(pr, "*", "*.jsonl"), filepath.Join(pr, "*", "*", "subagents", "*.jsonl")}
	case "codex":
		globs = []string{filepath.Join(m.home, ".codex", "sessions", "*", "*", "*", "*.jsonl")}
	case "pi", "omp":
		globs = []string{filepath.Join(m.home, "."+m.agent, "agent", "sessions", "*", "*.jsonl")}
	case "agy":
		globs = []string{filepath.Join(m.home, ".gemini", "antigravity-cli", "brain", "*", ".system_generated", "logs", "transcript_full.jsonl")}
	}
	var out []string
	for _, g := range globs {
		ps, _ := filepath.Glob(g)
		out = append(out, ps...)
	}
	return out
}

// claudeLine reads an assistant entry. Claude Code writes one entry per
// content block of a message, each with the message's usage so far, so a
// message is counted once: what its entries add over the last one seen.
func (m *Meter) claudeLine(line []byte) (Record, bool) {
	if !bytes.Contains(line, []byte(`"usage"`)) {
		return Record{}, false
	}
	var e struct {
		Type      string `json:"type"`
		RequestID string `json:"requestId"`
		Message   *struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage *struct {
				Input       int64 `json:"input_tokens"`
				Output      int64 `json:"output_tokens"`
				CacheRead   int64 `json:"cache_read_input_tokens"`
				CacheCreate int64 `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.Message == nil || e.Message.Usage == nil {
		return Record{}, false
	}
	if e.Message.Model == "" || e.Message.Model == "<synthetic>" {
		return Record{}, false
	}
	u := e.Message.Usage
	cur := Record{Model: e.Message.Model, Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheCreate}
	key := e.Message.ID + "/" + e.RequestID
	if e.Message.ID == "" && e.RequestID == "" {
		return cur, true
	}
	return m.grown(key, cur), true
}

// grown is what cur adds to what was counted of the message key.
func (m *Meter) grown(key string, cur Record) Record {
	prev, had := m.seen[key]
	d := Record{
		Continued:  had,
		Model:      cur.Model,
		Input:      max(0, cur.Input-prev.Input),
		Output:     max(0, cur.Output-prev.Output),
		CacheRead:  max(0, cur.CacheRead-prev.CacheRead),
		CacheWrite: max(0, cur.CacheWrite-prev.CacheWrite),
	}
	m.seen[key] = Record{
		Model:      cur.Model,
		Input:      max(cur.Input, prev.Input),
		Output:     max(cur.Output, prev.Output),
		CacheRead:  max(cur.CacheRead, prev.CacheRead),
		CacheWrite: max(cur.CacheWrite, prev.CacheWrite),
	}
	if !had {
		m.order = append(m.order, key)
		if len(m.order) > maxSeen {
			delete(m.seen, m.order[0])
			m.order = m.order[1:]
		}
	}
	return d
}

type codexTokens struct {
	Input      int64 `json:"input_tokens"`
	Cached     int64 `json:"cached_input_tokens"`
	CacheWrite int64 `json:"cache_write_input_tokens"`
	Output     int64 `json:"output_tokens"`
}

type codexWindow struct {
	UsedPercent   float64 `json:"used_percent"`
	WindowMinutes int64   `json:"window_minutes"`
	ResetsAt      *int64  `json:"resets_at"`
}

// codexLine reads a rollout line: turn_context names the model, and a
// token_count event carries the session's running totals (counted as what
// they grew by, so a repeated event adds nothing) and the account's rate
// limits as the backend last reported them.
func (f *file) codexLine(line []byte) (Record, []proto.QuotaWindow, bool) {
	var e struct {
		Type    string `json:"type"`
		Payload struct {
			Type  string `json:"type"`
			Model string `json:"model"`
			Info  *struct {
				Total *codexTokens `json:"total_token_usage"`
			} `json:"info"`
			RateLimits *struct {
				LimitID   string       `json:"limit_id"`
				Primary   *codexWindow `json:"primary"`
				Secondary *codexWindow `json:"secondary"`
			} `json:"rate_limits"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &e) != nil {
		return Record{}, nil, false
	}
	if e.Type == "turn_context" && e.Payload.Model != "" {
		f.model = e.Payload.Model
		return Record{}, nil, false
	}
	if e.Type != "event_msg" || e.Payload.Type != "token_count" {
		return Record{}, nil, false
	}
	var quota []proto.QuotaWindow
	if rl := e.Payload.RateLimits; rl != nil {
		group := ""
		if rl.LimitID != "" && rl.LimitID != "codex" {
			group = rl.LimitID
		}
		for _, w := range []*codexWindow{rl.Primary, rl.Secondary} {
			if w == nil {
				continue
			}
			qw := proto.QuotaWindow{Group: group, Name: windowName(w.WindowMinutes), UsedPercent: w.UsedPercent}
			if w.ResetsAt != nil {
				qw.ResetsAt = *w.ResetsAt
			}
			quota = append(quota, qw)
		}
	}
	if e.Payload.Info == nil || e.Payload.Info.Total == nil {
		return Record{}, quota, false
	}
	t, p := *e.Payload.Info.Total, f.total
	f.total = t
	d := codexTokens{
		Input:      max(0, t.Input-p.Input),
		Cached:     max(0, t.Cached-p.Cached),
		CacheWrite: max(0, t.CacheWrite-p.CacheWrite),
		Output:     max(0, t.Output-p.Output),
	}
	// input_tokens includes the cached input and the cache writes.
	return Record{
		Model:      f.model,
		Input:      max(0, d.Input-d.Cached-d.CacheWrite),
		Output:     d.Output,
		CacheRead:  d.Cached,
		CacheWrite: d.CacheWrite,
	}, quota, true
}

// windowName names a rate-limit window by its length.
func windowName(minutes int64) string {
	switch {
	case minutes == 300:
		return "5h"
	case minutes == 10080:
		return "weekly"
	case minutes > 0 && minutes%1440 == 0:
		return fmt.Sprintf("%dd", minutes/1440)
	case minutes > 0 && minutes%60 == 0:
		return fmt.Sprintf("%dh", minutes/60)
	case minutes > 0:
		return fmt.Sprintf("%dm", minutes)
	}
	return "window"
}

// agyLine reads a finished model step; input_tokens excludes the cache.
func (f *file) agyLine(line []byte) (Record, bool) {
	if !bytes.Contains(line, []byte(`"input_tokens"`)) {
		return Record{}, false
	}
	var e struct {
		Step      *int   `json:"step_index"`
		Status    string `json:"status"`
		Model     string `json:"model"`
		Input     int64  `json:"input_tokens"`
		Output    int64  `json:"output_tokens"`
		CacheRead int64  `json:"cache_read_tokens"`
	}
	if json.Unmarshal(line, &e) != nil || e.Step == nil || e.Status != "DONE" || f.steps[*e.Step] {
		return Record{}, false
	}
	f.steps[*e.Step] = true
	return Record{Model: e.Model, Input: e.Input, Output: e.Output, CacheRead: e.CacheRead}, true
}

func readFrom(path string, off int64, n int) ([]byte, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file")
	}
	if st.Size() < off {
		return nil, fmt.Errorf("truncated")
	}
	buf := make([]byte, min(int64(n), st.Size()-off))
	k, err := fh.ReadAt(buf, off)
	if err != nil && err != io.EOF {
		return nil, err
	}
	return buf[:k], nil
}

// complete is data up to its last newline; nil when it has none.
func complete(data []byte) []byte {
	i := bytes.LastIndexByte(data, '\n')
	if i < 0 {
		return nil
	}
	return data[:i+1]
}

// Every is how often a session meters its CLI's files.
const Every = 2 * time.Second

func piUsage(line []byte) (Record, bool) {
	var p struct {
		Type    string
		Message struct {
			Role, Model string
			Usage       struct{ Input, Output, CacheRead, CacheWrite int64 }
		}
	}
	if json.Unmarshal(line, &p) != nil || p.Type != "message" || p.Message.Role != "assistant" {
		return Record{}, false
	}
	u := p.Message.Usage
	return Record{Model: p.Message.Model, Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite}, u.Input >= 0 && u.Output >= 0 && u.CacheRead >= 0 && u.CacheWrite >= 0
}
