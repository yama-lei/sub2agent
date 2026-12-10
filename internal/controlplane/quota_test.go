package controlplane

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/proto"
)

func openTestStore(t *testing.T) *SQLiteProvider {
	t.Helper()
	dir := t.TempDir()
	box, err := crypto.LoadOrCreateMasterKey("", filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := OpenSQLite(filepath.Join(dir, "db.sqlite"), box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

// A quota read takes one of the account's slots like a session, even on
// a rate-limited account, and gives its sign-in back decrypted.
func TestQuotaLeaseTakesASlotEvenInCooldown(t *testing.T) {
	ctx := context.Background()
	p := openTestStore(t)
	id, err := p.AddAccount(ctx, AddAccountParams{Agent: "claude", Name: "c-1", MaxConcurrency: 1,
		Credentials: map[string][]byte{".credentials.json": []byte(`{"t":1}`)}})
	if err != nil {
		t.Fatal(err)
	}
	l, err := p.LeaseAccount(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if string(l.Credentials[".credentials.json"]) != `{"t":1}` || l.Agent != "claude" {
		t.Fatalf("lease = %+v", l)
	}
	if _, err := p.LeaseAccount(ctx, id); !errors.Is(err, ErrAccountBusy) {
		t.Fatalf("second read: %v, want busy", err)
	}
	if err := p.ReleaseLease(ctx, l.LeaseID, ReleaseRateLimited); err != nil {
		t.Fatal(err)
	}
	l, err = p.LeaseAccount(ctx, id)
	if err != nil {
		t.Fatalf("read in cooldown: %v", err)
	}
	_ = p.ReleaseLease(ctx, l.LeaseID, ReleaseNormal)
	if _, err := p.LeaseAccount(ctx, "nope"); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("unknown account: %v", err)
	}
}

func TestQuotaReadingsStoredAndFailuresKeepTheLast(t *testing.T) {
	ctx := context.Background()
	p := openTestStore(t)
	id, err := p.AddAccount(ctx, AddAccountParams{Agent: "agy", Name: "a-1", MaxConcurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	qs, err := p.AccountQuotas(ctx)
	if err != nil || len(qs) != 1 || qs[0].ReadAt != 0 || len(qs[0].Windows) != 0 {
		t.Fatalf("never read: %+v %v", qs, err)
	}
	w := []proto.QuotaWindow{{Group: "Gemini Models", Name: "5h", UsedPercent: 40, ResetsAt: 1797095380}}
	t1 := time.Unix(1797000000, 0)
	if err := p.SaveQuota(ctx, id, w, "", t1); err != nil {
		t.Fatal(err)
	}
	if err := p.SaveQuota(ctx, id, nil, "agy usage: not signed in", t1.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	qs, _ = p.AccountQuotas(ctx)
	q := qs[0]
	if q.ReadAt != t1.Unix() || q.TriedAt != t1.Unix()+60 || q.Error != "agy usage: not signed in" || len(q.Windows) != 1 || q.Windows[0] != w[0] {
		t.Fatalf("after a failure: %+v", q)
	}
	if err := p.SaveQuota(ctx, id, w, "", t1.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if qs, _ = p.AccountQuotas(ctx); qs[0].Error != "" || qs[0].ReadAt != t1.Unix()+120 {
		t.Fatalf("after a good read: %+v", qs[0])
	}
}

// An API-key account bills per token and has no subscription windows:
// it is neither listed for quota nor leased for a quota read (a read
// would spend the key for nothing).
func TestAPIKeyAccountHasNoQuotaToRead(t *testing.T) {
	ctx := context.Background()
	p := openTestStore(t)
	id, _, err := p.SaveSignIn(ctx, SaveSignInParams{SignedIn: SignedIn{Agent: "codex", Identity: "key-1",
		Method: MethodCodexAPIKey, Env: map[string]string{"OPENAI_API_KEY": "sk-test"}}})
	if err != nil {
		t.Fatal(err)
	}
	qs, err := p.AccountQuotas(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range qs {
		if q.AccountID == id {
			t.Fatalf("API-key account listed for quota: %+v", q)
		}
	}
	if _, err := p.LeaseAccount(ctx, id); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("quota lease of an API-key account: %v, want ErrNoAccount", err)
	}
}
