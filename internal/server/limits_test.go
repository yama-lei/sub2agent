package server_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/proto"
)

func claudeUsage(id string, output string) string {
	return `echo '{"type":"assistant","requestId":"` + id + `","message":{"id":"` + id +
		`","model":"claude-opus-5-5","usage":{"input_tokens":1,"output_tokens":` + output + `}}}' >> "$proj/` + sidA + `.jsonl"`
}

// A 429 released the running session's lease: what it spent afterwards was
// recorded for nobody, past the daily budget, and its account slot was
// handed out while the CLI still used it.
func TestUsageAfterARateLimitIsStillTheUsers(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	fake := fakeClaude(t, tmp, `
echo '{"kind":"headers","status":429,"limits":{"retry-after":"3600"}}' >> "$SUB2AGENT_TAP_FILE"
sleep 1
`+claudeUsage("r1", "1000")+`
exec sleep 600`)
	srv := startTestServer(t, map[string]string{"claude": fake}, nil)
	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, validHello("claude", tmp))
	rc.waitFor(proto.FrameWelcome, 10*time.Second)
	sendPrelude(rc, nil)
	if models := usageOf(t, srv, 1); len(models) != 1 || models[0].OutputTokens != 1000 {
		t.Fatalf("the user's usage after a 429: %+v", models)
	}
	ctx := context.Background()
	if ready, err := srv.CP.AgentReady(ctx, "claude", time.Now().Add(30*time.Minute)); err != nil || ready {
		t.Fatalf("ready = %v, %v: the account must cool down until the reset the vendor named", ready, err)
	}
	accs, err := srv.CP.ListAccounts(ctx)
	if err != nil || len(accs) != 1 || accs[0].ActiveLeases != 1 {
		t.Fatalf("accounts = %+v, %v: the running session must keep its slot", accs, err)
	}
}

// The budget was only checked when a session started, so one long session
// could spend any amount.
func TestRunningSessionStopsAtTheDailyBudget(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	// 1M output tokens of claude-opus-5-5: $20, past the tester's $10.
	fake := fakeClaude(t, tmp, claudeUsage("r1", "1000000")+"\nexec sleep 600")
	srv := startTestServer(t, map[string]string{"claude": fake}, nil)
	rc, id := startRawSession(t, srv, "claude", tmp)
	var msg string
	for {
		env, err := rc.next(15 * time.Second)
		if err != nil {
			t.Fatalf("the session went on past the budget: %v", err)
		}
		if env.Type == proto.FrameError {
			var p struct{ Message string }
			_ = json.Unmarshal(env.Payload, &p)
			msg = p.Message
		}
		if env.Type == proto.FrameClose {
			break
		}
	}
	if !strings.Contains(msg, "daily budget") {
		t.Fatalf("the client was told %q", msg)
	}
	end := waitRow(t, srv, id, func(r controlplane.SessionRow) bool { return r.Status == "ended" })
	if end.EndReason != "budget" {
		t.Fatalf("end reason = %q", end.EndReason)
	}
}
