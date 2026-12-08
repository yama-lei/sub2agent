package controlplane

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/bayma888/sub2agent/internal/crypto"
)

func TestSQLiteProviderLifecycle(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	box, err := crypto.LoadOrCreateMasterKey("", filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	p, err := OpenSQLite(filepath.Join(dir, "sub2agent.db"), box)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer p.Close()

	_, rawKey, err := p.CreateUser(ctx, "alice", []string{"claude"}, 1.0)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	principal, err := p.Authenticate(ctx, rawKey)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if _, err := p.Authenticate(ctx, "wrong-key"); err != ErrUnauthorized {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}

	acc1, err := p.AddAccount(ctx, AddAccountParams{
		Agent:          "claude",
		Name:           "claude-1",
		Credentials:    map[string][]byte{".credentials.json": []byte(`{"token":"secret-1"}`)},
		ProxyURL:       "socks5://u:p@1.2.3.4:1080",
		MaxConcurrency: 1,
		Priority:       200,
	})
	if err != nil {
		t.Fatalf("AddAccount 1: %v", err)
	}
	acc2, err := p.AddAccount(ctx, AddAccountParams{
		Agent:          "claude",
		Name:           "claude-2",
		Credentials:    map[string][]byte{".credentials.json": []byte(`{"token":"secret-2"}`)},
		MaxConcurrency: 1,
		Priority:       100,
	})
	if err != nil {
		t.Fatalf("AddAccount 2: %v", err)
	}

	// Disallowed agent is rejected.
	if _, err := p.AcquireLease(ctx, LeaseRequest{Principal: principal, Agent: "codex"}); err != ErrAgentDenied {
		t.Fatalf("expected ErrAgentDenied, got %v", err)
	}

	// Highest priority account is leased first with decrypted secrets.
	l1, err := p.AcquireLease(ctx, LeaseRequest{Principal: principal, Agent: "claude", StickySession: "sess-1"})
	if err != nil {
		t.Fatalf("AcquireLease 1: %v", err)
	}
	if l1.AccountID != acc1 || l1.ProxyURL != "socks5://u:p@1.2.3.4:1080" || string(l1.Credentials[".credentials.json"]) != `{"token":"secret-1"}` {
		t.Fatalf("unexpected lease 1: %+v", l1)
	}

	// Concurrency cap=1 forces second concurrent lease onto acc2.
	l2, err := p.AcquireLease(ctx, LeaseRequest{Principal: principal, Agent: "claude"})
	if err != nil {
		t.Fatalf("AcquireLease 2: %v", err)
	}
	if l2.AccountID != acc2 {
		t.Fatalf("expected acc2, got %s", l2.AccountID)
	}

	// Pool saturated -> ErrNoAccount.
	if _, err := p.AcquireLease(ctx, LeaseRequest{Principal: principal, Agent: "claude"}); err != ErrNoAccount {
		t.Fatalf("expected ErrNoAccount, got %v", err)
	}

	// Release acc1 with rate limit -> enters cooldown, so even after release sticky falls over to acc2.
	if err := p.ReleaseLease(ctx, l1.LeaseID, ReleaseRateLimited); err != nil {
		t.Fatalf("ReleaseLease 1: %v", err)
	}
	if err := p.ReleaseLease(ctx, l2.LeaseID, ReleaseNormal); err != nil {
		t.Fatalf("ReleaseLease 2: %v", err)
	}
	l3, err := p.AcquireLease(ctx, LeaseRequest{Principal: principal, Agent: "claude", StickySession: "sess-1"})
	if err != nil {
		t.Fatalf("AcquireLease 3: %v", err)
	}
	if l3.AccountID != acc2 {
		t.Fatalf("expected failover to acc2 while acc1 cooling down, got %s", l3.AccountID)
	}

	// Report usage exceeding daily budget -> next lease blocked.
	if err := p.ReportUsage(ctx, l3.LeaseID, UsageReport{SessionID: "sess-1", Agent: "claude", Model: "sonnet", CostUSD: 1.5}); err != nil {
		t.Fatalf("ReportUsage: %v", err)
	}
	_ = p.ReleaseLease(ctx, l3.LeaseID, ReleaseNormal)
	if _, err := p.AcquireLease(ctx, LeaseRequest{Principal: principal, Agent: "claude"}); err != ErrBudgetReached {
		t.Fatalf("expected ErrBudgetReached, got %v", err)
	}
}
