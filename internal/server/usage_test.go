package server_test

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// usageOf waits for the user's usage today to reach turns turns.
func usageOf(t *testing.T, srv *testServer, turns int64) []proto.UsageModel {
	t.Helper()
	return usageWhen(t, srv, func(turnsNow, _ int64) bool { return turnsNow >= turns })
}

// usageWhen waits until done accepts the turns and output tokens of the
// user's usage today. A turn is stored as several rows, one for each time the
// CLI wrote it, so a turn that is there may still lack its last tokens.
func usageWhen(t *testing.T, srv *testServer, done func(turns, output int64) bool) []proto.UsageModel {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, models, err := srv.CP.UsageSince(context.Background(), srv.UserID, controlplane.DayStart(time.Now()))
		if err != nil {
			t.Fatal(err)
		}
		var turns, output int64
		for _, m := range models {
			turns += m.Turns
			output += m.OutputTokens
		}
		if done(turns, output) || time.Now().After(deadline) {
			return models
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// runToExit runs one session of the configured agent to its end.
func runToExit(t *testing.T, srv *testServer, agent, cwd string) {
	t.Helper()
	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, validHello(agent, cwd))
	rc.waitFor(proto.FrameWelcome, 10*time.Second)
	sendPrelude(rc, nil)
	rc.waitFor(proto.FrameClose, 20*time.Second)
}

// Live, claude 2.1.340 ignored the tap's --preload, so no session ever
// wrote a usage row and the daily budget never moved. Usage is metered
// from the transcript the CLI writes, and priced.
func TestClaudeSessionUsageIsRecordedFromItsTranscript(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	line := `{"type":"assistant","requestId":"req_1","message":{"id":"msg_1","model":"claude-opus-5-5","usage":{"input_tokens":1000,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":%d}}}`
	fake := fakeClaude(t, tmp, `
f="$proj/`+sidA+`.jsonl"
echo '`+sprintf(line, 10)+`' >> "$f"
echo '`+sprintf(line, 500)+`' >> "$f"`)
	srv := startTestServer(t, map[string]string{"claude": fake}, nil)
	runToExit(t, srv, "claude", tmp)
	models := usageWhen(t, srv, func(_, output int64) bool { return output >= 500 })
	if len(models) != 1 {
		t.Fatalf("usage rows: %+v", models)
	}
	m := models[0]
	// claude-opus-5-5 lists at $4 in, $20 out per million tokens.
	want := (1000*4.0 + 500*20.0) / 1e6
	if m.Turns != 1 || m.Model != "claude-opus-5-5" || m.InputTokens != 1000 || m.OutputTokens != 500 || math.Abs(m.CostUSD-want) > 1e-9 {
		t.Fatalf("recorded %+v, want 1 turn of 1000 in / 500 out costing $%v", m, want)
	}
}

// With usage recorded but never priced, cost_usd stayed 0 and a user
// spent past their daily budget unchecked.
func TestSpendingPastTheDailyBudgetStopsTheNextSession(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	// 1M output tokens of claude-opus-5-5: $20, past the tester's $10.
	fake := fakeClaude(t, tmp, `
echo '{"type":"assistant","requestId":"r","message":{"id":"m","model":"claude-opus-5-5","usage":{"input_tokens":1,"output_tokens":1000000}}}' >> "$proj/`+sidA+`.jsonl"`)
	srv := startTestServer(t, map[string]string{"claude": fake}, nil)
	runToExit(t, srv, "claude", tmp)
	usageOf(t, srv, 1)
	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, validHello("claude", tmp))
	expectRejected(t, rc, "quota")
}

// codex's rollout is metered the same way, and the rate limits in it are
// kept as the account's quota reading.
func TestCodexRolloutUsageAndRateLimitsAreRecorded(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	fake := filepath.Join(tmp, "codex")
	script := `#!/bin/sh
d="$CODEX_HOME/sessions/2026/12/10"
mkdir -p "$d"
f="$d/rollout-2026-12-10T00-00-00-0000.jsonl"
echo '{"type":"turn_context","payload":{"model":"gpt-6-luna"}}' >> "$f"
echo '{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":3000,"cached_input_tokens":2000,"output_tokens":100}},"rate_limits":{"limit_id":"codex","primary":{"used_percent":42,"window_minutes":300,"resets_at":1795017215},"secondary":{"used_percent":7,"window_minutes":10080,"resets_at":1795500000}}}}' >> "$f"
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := startTestServer(t, map[string]string{"codex": fake}, nil)
	runToExit(t, srv, "codex", tmp)
	models := usageOf(t, srv, 1)
	if len(models) != 1 || models[0].Model != "gpt-6-luna" || models[0].InputTokens != 1000 || models[0].CacheRead != 2000 || models[0].CostUSD <= 0 {
		t.Fatalf("usage rows: %+v", models)
	}
	qs, err := srv.CP.AccountQuotas(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(qs) != 1 || qs[0].ReadAt == 0 || len(qs[0].Windows) != 2 ||
		qs[0].Windows[0] != (proto.QuotaWindow{Name: "5h", UsedPercent: 42, ResetsAt: 1795017215}) {
		t.Fatalf("quota = %+v", qs)
	}
}

func sprintf(format string, a ...any) string { return fmt.Sprintf(format, a...) }
