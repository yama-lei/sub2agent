package server_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// A session whose CLI met a 429 lost its lease while it went on: its slot
// was leased again, and what it spent from then on was billed to nobody.
func TestRateLimitedSessionKeepsItsSlotAndIsStillBilled(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	reset := time.Now().Add(2 * time.Hour).Unix()
	goOn := filepath.Join(tmp, "go-on")
	fake := fakeClaude(t, tmp, fmt.Sprintf(`
echo '{"kind":"headers","status":429,"limits":{"anthropic-ratelimit-unified-status":"rejected","anthropic-ratelimit-unified-reset":"%d"}}' >> "$SUB2AGENT_TAP_FILE"
n=0
while [ ! -e '%s' ] && [ $n -lt 300 ]; do sleep 0.1; n=$((n+1)); done
echo '{"type":"assistant","requestId":"r","message":{"id":"m","model":"claude-opus-5-5","usage":{"input_tokens":1000,"output_tokens":500}}}' >> "$proj/%s.jsonl"`, reset, goOn, sidA))
	srv := startTestServer(t, map[string]string{"claude": fake}, nil)
	accts, err := srv.CP.ListAccounts(ctx)
	if err != nil || len(accts) != 1 {
		t.Fatalf("accounts: %+v %v", accts, err)
	}
	acct, one := accts[0].ID, 1
	if err := srv.CP.UpdateAccount(ctx, acct, controlplane.UpdateAccountParams{MaxConcurrency: &one}); err != nil {
		t.Fatal(err)
	}

	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, validHello("claude", tmp))
	rc.waitFor(proto.FrameWelcome, 10*time.Second)
	sendPrelude(rc, nil)
	var until time.Time
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if accts, err = srv.CP.ListAccounts(ctx); err != nil {
			t.Fatal(err)
		}
		if until = accts[0].CooldownUntil; until.After(time.Now()) {
			break
		}
	}
	if until.Unix() != reset {
		t.Errorf("cools down until %v, want the vendor's %v", until, time.Unix(reset, 0))
	}
	if l, err := srv.CP.LeaseAccount(ctx, acct); !errors.Is(err, controlplane.ErrAccountBusy) {
		t.Errorf("the running session's slot was free: %v", err)
		if err == nil {
			_ = srv.CP.ReleaseLease(ctx, l.LeaseID, controlplane.ReleaseNormal)
		}
	}

	if err := os.WriteFile(goOn, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rc.waitFor(proto.FrameClose, 20*time.Second)
	if models := usageOf(t, srv, 1); len(models) != 1 || models[0].OutputTokens != 500 {
		t.Errorf("usage of the session's user: %+v", models)
	}
}
