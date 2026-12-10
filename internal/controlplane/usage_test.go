package controlplane

import (
	"context"
	"testing"
	"time"
)

func insertUsage(t *testing.T, p *SQLiteProvider, uid, agent, model string, in, out int64, cost float64, at time.Time) {
	t.Helper()
	_, err := p.db.Exec(`INSERT INTO usage_logs(id, session_id, user_id, account_id, agent, model, input_tokens, output_tokens, cache_read, cache_create, cost_usd, created_at)
		VALUES(?, 's', ?, '', ?, ?, ?, ?, 0, 0, ?, ?)`, at.String()+uid+model, uid, agent, model, in, out, cost, at.Unix())
	if err != nil {
		t.Fatal(err)
	}
}

// TestUsageSinceBucketsByUTCDayAndOnlyTheUser pins that usage rows are
// grouped into UTC days, rows before since are left out, and another
// user's rows never appear.
func TestUsageSinceBucketsByUTCDayAndOnlyTheUser(t *testing.T) {
	p, uid := openTestProvider(t)
	ctx := context.Background()
	other, _, err := p.CreateUser(ctx, "other", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	today := DayStart(time.Now())
	yesterday := today.AddDate(0, 0, -1)
	insertUsage(t, p, uid, "claude", "opus", 100, 10, 1.5, today.Add(time.Minute))
	insertUsage(t, p, uid, "claude", "sonnet", 50, 5, 0.25, today.Add(2*time.Minute))
	insertUsage(t, p, uid, "claude", "opus", 7, 1, 0.5, yesterday.Add(23*time.Hour+59*time.Minute))
	insertUsage(t, p, uid, "claude", "opus", 9, 9, 9, yesterday.Add(-time.Second)) // before since
	insertUsage(t, p, other, "claude", "opus", 1000, 1000, 100, today.Add(time.Minute))

	days, models, err := p.UsageSince(ctx, uid, yesterday)
	if err != nil {
		t.Fatal(err)
	}
	td, yd := days[today.Format("2006-01-02")], days[yesterday.Format("2006-01-02")]
	if td.Turns != 2 || td.InputTokens != 150 || td.CostUSD != 1.75 {
		t.Errorf("today = %+v", td)
	}
	if yd.Turns != 1 || yd.InputTokens != 7 || yd.CostUSD != 0.5 {
		t.Errorf("yesterday = %+v", yd)
	}
	if len(days) != 2 {
		t.Errorf("days = %v, want only today and yesterday", days)
	}
	if len(models) != 2 || models[0].Model != "opus" || models[0].CostUSD != 2 || models[1].Model != "sonnet" {
		t.Errorf("models = %+v, want opus (2.00) then sonnet", models)
	}

	spent, err := p.SpentSince(ctx, uid, today)
	if err != nil || spent != 1.75 {
		t.Errorf("SpentSince today = %v, %v; want 1.75", spent, err)
	}
}

// TestAgentReadyIgnoresDisabledAndCoolingAccounts pins that ready means an
// active account out of cooldown exists, and nothing else counts.
func TestAgentReadyIgnoresDisabledAndCoolingAccounts(t *testing.T) {
	p, _ := openTestProvider(t)
	ctx := context.Background()
	now := time.Now()
	if ok, _ := p.AgentReady(ctx, "codex", now); ok {
		t.Fatal("ready with no account")
	}
	if _, err := p.AddAccount(ctx, AddAccountParams{Agent: "codex", Name: "c1", MaxConcurrency: 1}); err != nil {
		t.Fatal(err)
	}
	if ok, err := p.AgentReady(ctx, "codex", now); !ok || err != nil {
		t.Fatalf("active account not ready: %v", err)
	}
	if _, err := p.db.Exec(`UPDATE accounts SET cooldown_until = ? WHERE name = 'c1'`, now.Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if ok, _ := p.AgentReady(ctx, "codex", now); ok {
		t.Error("cooling account counted as ready")
	}
	if _, err := p.db.Exec(`UPDATE accounts SET cooldown_until = 0`); err != nil {
		t.Fatal(err)
	}
	if err := p.SetAccountStatus(ctx, "c1", "disabled"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := p.AgentReady(ctx, "codex", now); ok {
		t.Error("disabled account counted as ready")
	}
}
