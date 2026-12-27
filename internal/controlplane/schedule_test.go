package controlplane

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
)

func addTestAccount(t *testing.T, p *SQLiteProvider, name string, slots, priority int) string {
	t.Helper()
	id, err := p.AddAccount(context.Background(), AddAccountParams{Agent: "claude", Name: name, MaxConcurrency: slots, Priority: priority})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func saveTestQuota(t *testing.T, p *SQLiteProvider, id string, at time.Time, w ...proto.QuotaWindow) {
	t.Helper()
	if err := p.SaveQuota(context.Background(), id, w, "", at); err != nil {
		t.Fatal(err)
	}
}

// leaseOne leases a claude account and returns the lease.
func leaseOne(t *testing.T, p *SQLiteProvider, req LeaseRequest) *AccountLease {
	t.Helper()
	req.Agent = "claude"
	l, err := p.AcquireLease(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func cooldownOf(t *testing.T, p *SQLiteProvider, id string) time.Time {
	t.Helper()
	var until int64
	if err := p.db.QueryRow(`SELECT cooldown_until FROM accounts WHERE id = ?`, id).Scan(&until); err != nil {
		t.Fatal(err)
	}
	return time.Unix(until, 0)
}

// A rate-limited account came back after five minutes whatever its limit,
// so sessions were sent to an account that refused them for hours more.
func TestCooldownLastsUntilTheExhaustedWindowResets(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	in := func(d time.Duration) int64 { return now.Add(d).Unix() }
	const fallback = 5 * time.Minute
	for _, c := range []struct {
		name    string
		windows []proto.QuotaWindow
		vendor  time.Time
		want    time.Duration
	}{
		{"the 5h window is used up", []proto.QuotaWindow{{Name: "5h", UsedPercent: 100, ResetsAt: in(3 * time.Hour)}, {Name: "weekly", UsedPercent: 40, ResetsAt: in(90 * time.Hour)}}, time.Time{}, 3 * time.Hour},
		{"both windows are used up", []proto.QuotaWindow{{Name: "5h", UsedPercent: 100, ResetsAt: in(3 * time.Hour)}, {Name: "weekly", UsedPercent: 100, ResetsAt: in(90 * time.Hour)}}, time.Time{}, 90 * time.Hour},
		{"the vendor's own time beats the reading", []proto.QuotaWindow{{Name: "5h", UsedPercent: 100, ResetsAt: in(3 * time.Hour)}}, now.Add(2 * time.Hour), 2 * time.Hour},
		{"no reading", nil, time.Time{}, fallback},
		{"nothing used up", []proto.QuotaWindow{{Name: "5h", UsedPercent: 80, ResetsAt: in(3 * time.Hour)}}, time.Time{}, fallback},
		{"used up, reset unknown", []proto.QuotaWindow{{Name: "5h", UsedPercent: 100}}, time.Time{}, fallback},
		{"used up, reset past", []proto.QuotaWindow{{Name: "5h", UsedPercent: 100, ResetsAt: in(-time.Hour)}}, time.Time{}, fallback},
		{"used up, reset months away", []proto.QuotaWindow{{Name: "weekly", UsedPercent: 100, ResetsAt: in(90 * 24 * time.Hour)}}, time.Time{}, fallback},
		{"one model's window is used up", []proto.QuotaWindow{{Name: "weekly_opus", UsedPercent: 100, ResetsAt: in(90 * time.Hour)}}, time.Time{}, fallback},
		{"one model group's window is used up", []proto.QuotaWindow{{Group: "Gemini Models", Name: "5h", UsedPercent: 100, ResetsAt: in(3 * time.Hour)}}, time.Time{}, fallback},
		{"vendor time past", nil, now.Add(-time.Hour), fallback},
		{"vendor time months away", nil, now.Add(90 * 24 * time.Hour), fallback},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := openTestStore(t)
			id := addTestAccount(t, p, "a", 1, 100)
			if c.windows != nil {
				saveTestQuota(t, p, id, now, c.windows...)
			}
			if err := p.CoolDown(context.Background(), id, c.vendor); err != nil {
				t.Fatal(err)
			}
			if got := cooldownOf(t, p, id).Sub(now); got < c.want-time.Second || got > c.want+5*time.Second {
				t.Fatalf("cools down for %v, want %v", got, c.want)
			}
		})
	}
}

// The CLI retries a 429, and a later answer need not name the reset.
func TestLaterRateLimitDoesNotShortenACooldown(t *testing.T) {
	ctx := context.Background()
	p := openTestStore(t)
	id := addTestAccount(t, p, "a", 1, 100)
	reset := time.Now().Add(3 * time.Hour).Truncate(time.Second)
	for _, at := range []time.Time{reset, {}} {
		if err := p.CoolDown(ctx, id, at); err != nil {
			t.Fatal(err)
		}
	}
	if got := cooldownOf(t, p, id); !got.Equal(reset) {
		t.Fatalf("cooldown until %v, want %v", got, reset)
	}
}

// Cooling an account down ended the lease that saw the 429, though its
// session went on: the slot was given away and later usage had no owner.
func TestCooldownKeepsTheLiveLeaseItsSlotAndItsUsage(t *testing.T) {
	ctx := context.Background()
	p := openTestStore(t)
	uid, _, err := p.CreateUser(ctx, "alice", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	id := addTestAccount(t, p, "a", 1, 100)
	l := leaseOne(t, p, LeaseRequest{Principal: &Principal{UserID: uid}})
	if err := p.CoolDown(ctx, id, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.AcquireLease(ctx, LeaseRequest{Agent: "claude"}); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("leased a cooling account: %v", err)
	}
	if _, err := p.LeaseAccount(ctx, id); !errors.Is(err, ErrAccountBusy) {
		t.Fatalf("the live session's slot was given away: %v", err)
	}
	if err := p.Heartbeat(ctx, l.LeaseID); err != nil {
		t.Fatal(err)
	}
	if err := p.ReportUsage(ctx, l.LeaseID, UsageReport{SessionID: "s", Agent: "claude", Model: "m", CostUSD: 2}); err != nil {
		t.Fatal(err)
	}
	if spent, err := p.SpentSince(ctx, uid, DayStart(time.Now())); err != nil || spent != 2 {
		t.Fatalf("user spent %v (%v), want 2", spent, err)
	}
	if err := p.ReleaseLease(ctx, l.LeaseID, ReleaseNormal); err != nil {
		t.Fatal(err)
	}
	if _, err := p.LeaseAccount(ctx, id); err != nil {
		t.Fatalf("slot not freed at the end: %v", err)
	}
}

// Accounts of one priority were leased by id: the first one was drained
// while the others kept their whole allowance.
func TestLeasePrefersTheAccountWithTheMostQuotaLeft(t *testing.T) {
	now := time.Now()
	soon, past := now.Add(time.Hour).Unix(), now.Add(-time.Minute).Unix()
	five := func(used float64, resets int64) []proto.QuotaWindow {
		return []proto.QuotaWindow{{Name: "5h", UsedPercent: used, ResetsAt: resets}}
	}
	for _, c := range []struct {
		name       string
		worse      []proto.QuotaWindow
		better     []proto.QuotaWindow
		worseRead  time.Time
		betterRead time.Time
	}{
		{"more left wins", five(70, soon), five(20, soon), now, now},
		{"the tightest window counts", []proto.QuotaWindow{{Name: "5h", UsedPercent: 0, ResetsAt: soon}, {Name: "weekly", UsedPercent: 95, ResetsAt: soon}}, five(60, soon), now, now},
		{"a window past its reset is full again", five(10, soon), five(100, past), now, now},
		{"no reading beats a nearly used up one", five(90, soon), nil, now, now},
		{"a mostly unused one beats no reading", nil, five(10, soon), now, now},
		{"an old reading without a reset time is over", five(50, soon), five(100, 0), now, now.AddDate(0, 0, -8)},
	} {
		// Either order of the accounts' (random) ids must give one answer.
		for _, betterFirst := range []bool{true, false} {
			p := openTestStore(t)
			a, b := addTestAccount(t, p, "a", 1, 100), addTestAccount(t, p, "b", 1, 100)
			if a > b {
				a, b = b, a
			}
			better, worse := a, b
			if !betterFirst {
				better, worse = b, a
			}
			if c.better != nil {
				saveTestQuota(t, p, better, c.betterRead, c.better...)
			}
			if c.worse != nil {
				saveTestQuota(t, p, worse, c.worseRead, c.worse...)
			}
			if l := leaseOne(t, p, LeaseRequest{}); l.AccountID != better {
				t.Errorf("%s (better id first: %v): leased the wrong account", c.name, betterFirst)
			}
		}
	}
}

func TestLeaseSpreadsSessionsOverEqualAccounts(t *testing.T) {
	p := openTestStore(t)
	addTestAccount(t, p, "a", 2, 100)
	addTestAccount(t, p, "b", 2, 100)
	got := map[string]int{}
	for range 4 {
		got[leaseOne(t, p, LeaseRequest{}).AccountID]++
		if len(got) == 1 {
			for _, n := range got {
				if n > 1 {
					t.Fatal("the second session went to the busy account while the other was idle")
				}
			}
		}
	}
	if len(got) != 2 {
		t.Fatalf("leases per account: %v", got)
	}
}

// Quota orders accounts of one priority only, and never moves a session
// off its account.
func TestQuotaDoesNotOutrankPriorityStickinessOrExclusion(t *testing.T) {
	now := time.Now()
	soon := now.Add(time.Hour).Unix()
	p := openTestStore(t)
	low, high := addTestAccount(t, p, "low", 2, 100), addTestAccount(t, p, "high", 2, 200)
	saveTestQuota(t, p, low, now, proto.QuotaWindow{Name: "5h", UsedPercent: 0, ResetsAt: soon})
	saveTestQuota(t, p, high, now, proto.QuotaWindow{Name: "5h", UsedPercent: 90, ResetsAt: soon})
	if l := leaseOne(t, p, LeaseRequest{}); l.AccountID != high {
		t.Fatal("quota outranked priority")
	}
	if l := leaseOne(t, p, LeaseRequest{StickySession: "s", ExcludeIDs: []string{high}}); l.AccountID != low {
		t.Fatal("leased an excluded account")
	}
	if l := leaseOne(t, p, LeaseRequest{StickySession: "s"}); l.AccountID != low {
		t.Fatal("the session lost its account")
	}
	// The numbers users see do not follow the quota.
	qs, err := p.AccountQuotas(context.Background())
	if err != nil || len(qs) != 2 || qs[0].AccountID != high || qs[1].AccountID != low {
		t.Fatalf("account order: %+v %v", qs, err)
	}
}

// New sessions kept going to an account whose allowance was known to be
// spent while another one of the pool had plenty, even one of less priority.
func TestSpentAccountIsLeasedLastUntilItsReset(t *testing.T) {
	for _, c := range []struct {
		name   string
		reset  time.Duration
		wantID int
	}{
		{"spent", time.Hour, 0},
		{"past its reset", -time.Minute, 1},
	} {
		p := openTestStore(t)
		ids := []string{addTestAccount(t, p, "low", 1, 100), addTestAccount(t, p, "high", 1, 200)}
		saveTestQuota(t, p, ids[1], time.Now(), proto.QuotaWindow{Name: "5h", UsedPercent: 100, ResetsAt: time.Now().Add(c.reset).Unix()})
		if l := leaseOne(t, p, LeaseRequest{}); l.AccountID != ids[c.wantID] {
			t.Errorf("%s: leased the wrong account first", c.name)
		}
		// The reading may be out of date: with nothing else free it still serves.
		if l := leaseOne(t, p, LeaseRequest{}); l.AccountID != ids[1-c.wantID] {
			t.Errorf("%s: the other account did not serve", c.name)
		}
	}
}

// Load is the share of an account's slots in use, not their number.
func TestLoadIsWeighedByTheAccountsSlots(t *testing.T) {
	p := openTestStore(t)
	small, big := addTestAccount(t, p, "small", 2, 100), addTestAccount(t, p, "big", 8, 100)
	for _, id := range []string{small, big, big} {
		if _, err := p.LeaseAccount(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	if l := leaseOne(t, p, LeaseRequest{}); l.AccountID != big {
		t.Fatal("leased the half full account while the other was a quarter full")
	}
}
