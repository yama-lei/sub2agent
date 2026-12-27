package drivers

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed tap.js
var tapJS []byte

// TapEvent is emitted by TapWatcher when Claude Code's passive tap records
// usage or rate-limit response headers.
type TapEvent struct {
	Kind        string
	Status      int
	Model       string
	InputTokens int64
	OutputToken int64
	CacheRead   int64
	CacheCreate int64
	RateLimited bool
	// ResetsAt is when the vendor said the limit behind a 429 ends; zero
	// when it did not say, or when the limit is one model's only.
	ResetsAt time.Time
}

// Tap manages the per-session tap.js preload file and passive JSONL log.
type Tap struct {
	Dir     string
	JSPath  string
	LogPath string
}

// NewTap writes tap.js into a private 0700 temp dir and returns env vars to attach.
func NewTap() (*Tap, map[string]string, error) {
	dir, err := os.MkdirTemp("", "sub2agent-tap-")
	if err != nil {
		return nil, nil, err
	}
	_ = os.Chmod(dir, 0o700)
	jsPath := filepath.Join(dir, "tap.js")
	logPath := filepath.Join(dir, "tap.jsonl")
	if err := os.WriteFile(jsPath, tapJS, 0o600); err != nil {
		os.RemoveAll(dir)
		return nil, nil, err
	}
	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		os.RemoveAll(dir)
		return nil, nil, err
	}
	env := map[string]string{
		"BUN_OPTIONS":        "--preload " + jsPath,
		"SUB2AGENT_TAP_FILE": logPath,
	}
	return &Tap{Dir: dir, JSPath: jsPath, LogPath: logPath}, env, nil
}

// Close removes the temporary tap directory.
func (t *Tap) Close() {
	if t != nil && t.Dir != "" {
		_ = os.RemoveAll(t.Dir)
	}
}

// Watch tails tap.jsonl and invokes onEvent until ctx is cancelled.
func (t *Tap) Watch(ctx context.Context, onEvent func(TapEvent)) {
	if t == nil {
		return
	}
	var offset int64
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			f, err := os.Open(t.LogPath)
			if err != nil {
				continue
			}
			if _, err := f.Seek(offset, 0); err != nil {
				f.Close()
				continue
			}
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 32<<10), 2<<20)
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if line == "" {
					continue
				}
				if ev, ok := parseTapLine(line); ok && onEvent != nil {
					onEvent(ev)
				}
			}
			if pos, err := f.Seek(0, 1); err == nil {
				offset = pos
			}
			f.Close()
		}
	}
}

// maxCooldown bounds ResetsAt: the tap's log is written inside the sandbox,
// so a session must not take an account away from everyone for days. After a
// longer limit the next 429 cools the account down again.
const maxCooldown = 6 * time.Hour

// limitReset reads when the limit behind a 429 ends from Anthropic's
// response headers: the subscription allowance's reset when that is what
// refused the request, else retry-after.
func limitReset(h map[string]string, now time.Time) time.Time {
	const unified = "anthropic-ratelimit-unified-"
	// Compared as seconds: a Duration or Time could overflow.
	in := func(secs int64) time.Time {
		return now.Add(time.Duration(min(secs, int64(maxCooldown/time.Second))) * time.Second)
	}
	if status := h[unified+"status"]; status == "rejected" || status == "" {
		if strings.HasPrefix(h[unified+"representative-claim"], "seven_day_") {
			return time.Time{} // one model's weekly limit; the others still answer
		}
		if at, err := strconv.ParseInt(h[unified+"reset"], 10, 64); err == nil && at > now.Unix() {
			return in(at - now.Unix())
		}
	}
	if secs, err := strconv.ParseInt(h["retry-after"], 10, 64); err == nil && secs > 0 {
		return in(secs)
	}
	return time.Time{}
}

func parseTapLine(line string) (TapEvent, bool) {
	var raw struct {
		Kind   string            `json:"kind"`
		Status int               `json:"status"`
		Model  string            `json:"model"`
		Limits map[string]string `json:"limits"`
		Usage  struct {
			InputTokens              int64 `json:"input_tokens"`
			OutputTokens             int64 `json:"output_tokens"`
			CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal([]byte(line), &raw) != nil {
		return TapEvent{}, false
	}
	switch raw.Kind {
	case "headers":
		ev := TapEvent{Kind: "headers", Status: raw.Status, RateLimited: raw.Status == 429}
		if ev.RateLimited {
			ev.ResetsAt = limitReset(raw.Limits, time.Now())
		}
		return ev, true
	case "usage":
		return TapEvent{
			Kind:        "usage",
			Model:       raw.Model,
			InputTokens: raw.Usage.InputTokens,
			OutputToken: raw.Usage.OutputTokens,
			CacheRead:   raw.Usage.CacheReadInputTokens,
			CacheCreate: raw.Usage.CacheCreationInputTokens,
		}, true
	default:
		return TapEvent{}, false
	}
}
