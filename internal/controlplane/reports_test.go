package controlplane

import (
	"context"
	"testing"
	"time"
)

// TestSessionProjectKeepsOnlyTheBaseName pins that the history never
// stores a client's full working directory.
func TestSessionProjectKeepsOnlyTheBaseName(t *testing.T) {
	for in, want := range map[string]string{
		"/home/alice/secret/my-project":  "my-project",
		"/home/alice/secret/my-project/": "my-project",
		`C:\Users\bob\work\api`:          "api",
		"":                               "",
		"/":                              "",
	} {
		if got := projectName(in); got != want {
			t.Errorf("projectName(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestEndStaleSessionsClosesOnlyLiveRows pins that a restart marks the
// last run's live sessions ended once, and never rewrites an ended row.
func TestEndStaleSessionsClosesOnlyLiveRows(t *testing.T) {
	p, uid := openTestProvider(t)
	ctx := context.Background()
	now := time.Now()
	for _, id := range []string{"s1", "s2"} {
		if err := p.RecordSessionStart(ctx, SessionStart{ID: id, UserID: uid, Agent: "claude", Mode: "pty", Cwd: "/x/proj", StartedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	code := 0
	if err := p.RecordSessionEnd(ctx, "s1", EndExited, &code); err != nil {
		t.Fatal(err)
	}
	n, err := p.EndStaleSessions(ctx)
	if err != nil || n != 1 {
		t.Fatalf("EndStaleSessions = %d, %v", n, err)
	}
	if n, _ := p.EndStaleSessions(ctx); n != 0 {
		t.Fatalf("second EndStaleSessions = %d", n)
	}
	if err := p.RecordSessionEnd(ctx, "s1", EndTerminated, nil); err != nil {
		t.Fatal(err)
	}
	rows, total, err := p.ListSessions(ctx, SessionFilter{UserID: uid})
	if err != nil || total != 2 {
		t.Fatalf("ListSessions = %d, %v", total, err)
	}
	got := map[string]SessionRow{}
	for _, r := range rows {
		got[r.ID] = r
	}
	if r := got["s1"]; r.Status != "ended" || r.EndReason != EndExited || r.ExitCode == nil || *r.ExitCode != 0 {
		t.Fatalf("s1 = %+v", r)
	}
	if r := got["s2"]; r.Status != "ended" || r.EndReason != EndRestart || r.Project != "proj" {
		t.Fatalf("s2 = %+v", r)
	}
}

// TestUsageSummaryFiltersAndOwnerTotals pins the admin usage report: the
// filters narrow every total, and by-user totals add up.
func TestUsageSummaryFiltersAndOwnerTotals(t *testing.T) {
	p, uid := openTestProvider(t)
	ctx := context.Background()
	other, _, err := p.CreateUser(ctx, "other", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	today := DayStart(time.Now()).Add(time.Hour)
	insertUsage(t, p, uid, "claude", "opus", 100, 10, 0, today)
	insertUsage(t, p, uid, "codex", "gpt", 50, 5, 0, today.Add(time.Minute))
	insertUsage(t, p, other, "claude", "opus", 7, 1, 0, today.Add(2*time.Minute))
	since := DayStart(time.Now())

	all, err := p.SummarizeUsage(ctx, UsageFilter{Since: since}, true)
	if err != nil {
		t.Fatal(err)
	}
	if all.Totals.Turns != 3 || all.Totals.InputTokens != 157 || len(all.Users) != 2 {
		t.Fatalf("all = %+v", all)
	}
	var sum int64
	for _, u := range all.Users {
		sum += u.InputTokens
	}
	if sum != 157 {
		t.Fatalf("per-user input tokens add up to %d", sum)
	}
	one, err := p.SummarizeUsage(ctx, UsageFilter{UserID: uid, Agent: "claude", Since: since}, false)
	if err != nil {
		t.Fatal(err)
	}
	if one.Totals.Turns != 1 || one.Totals.InputTokens != 100 || one.Users != nil {
		t.Fatalf("filtered = %+v", one)
	}
	recs, total, err := p.UsageRecords(ctx, UsageFilter{Since: since, Limit: 2}, 200)
	if err != nil || total != 3 || len(recs) != 2 {
		t.Fatalf("records = %d of %d, %v", len(recs), total, err)
	}
	if !recs[0].CreatedAt.After(recs[1].CreatedAt) {
		t.Fatal("records are not newest first")
	}
	c, err := p.CountUsers(ctx)
	if err != nil || c.Users != 2 {
		t.Fatalf("counts = %+v, %v", c, err)
	}
}

// TestRenameKeyOnlyTheOwnersLiveKey pins that a user can rename only
// their own key that is not revoked.
func TestRenameKeyOnlyTheOwnersLiveKey(t *testing.T) {
	p, uid := openTestProvider(t)
	ctx := context.Background()
	other, _, err := p.CreateUser(ctx, "other", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := p.ListKeys(ctx, uid)
	if err != nil || len(keys) == 0 {
		t.Fatalf("keys = %v, %v", keys, err)
	}
	kid := keys[0].ID
	if err := p.RenameKey(ctx, other, kid, "stolen"); err != ErrKeyNotFound {
		t.Fatalf("rename another user's key = %v", err)
	}
	if err := p.RenameKey(ctx, uid, kid, "laptop"); err != nil {
		t.Fatal(err)
	}
	keys, _ = p.ListKeys(ctx, uid)
	if keys[0].Name != "laptop" {
		t.Fatalf("name = %q", keys[0].Name)
	}
	if err := p.RevokeKey(ctx, uid, kid); err != nil {
		t.Fatal(err)
	}
	if err := p.RenameKey(ctx, uid, kid, "again"); err != ErrKeyNotFound {
		t.Fatalf("rename a revoked key = %v", err)
	}
}

// TestReportsCountAContinuedMessageAsOneTurn pins that a claude message
// written across two usage rows (the second marked turns = 0) is one turn
// in the admin reports and in the session history, as it is in /v1/usage.
func TestReportsCountAContinuedMessageAsOneTurn(t *testing.T) {
	p, uid := openTestProvider(t)
	ctx := context.Background()
	now := time.Now()
	if err := p.RecordSessionStart(ctx, SessionStart{ID: "s", UserID: uid, Agent: "claude", Mode: "pty", Cwd: "/x/p", StartedAt: now}); err != nil {
		t.Fatal(err)
	}
	insertUsage(t, p, uid, "claude", "opus", 10, 1, 0, now)
	insertUsage(t, p, uid, "claude", "opus", 0, 4, 0, now.Add(time.Second))
	if _, err := p.db.Exec(`UPDATE usage_logs SET turns = 0 WHERE created_at = ?`, now.Add(time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	since := DayStart(now)
	sum, err := p.SummarizeUsage(ctx, UsageFilter{Since: since}, true)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Totals.Turns != 1 || len(sum.Models) != 1 || sum.Models[0].Turns != 1 || len(sum.Users) != 1 || sum.Users[0].Turns != 1 {
		t.Fatalf("summary = %+v", sum)
	}
	sessions, _, err := p.ListSessions(ctx, SessionFilter{UserID: uid})
	if err != nil || len(sessions) != 1 || sessions[0].Turns != 1 {
		t.Fatalf("sessions = %+v, %v", sessions, err)
	}
	recs, _, err := p.UsageRecords(ctx, UsageFilter{Since: since}, 200)
	if err != nil || len(recs) != 2 || recs[0].Turns+recs[1].Turns != 1 {
		t.Fatalf("records = %+v, %v", recs, err)
	}
}
