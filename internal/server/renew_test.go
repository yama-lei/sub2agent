package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/crypto"
)

// A session is seeded with the sign-in as renewed just before it, and an
// account its vendor signed out is disabled and passed over, not handed to
// a session that would only fail to log in.
func TestSessionLeaseSkipsSignedOutAccountAndGetsRenewedSignIn(t *testing.T) {
	box, _ := crypto.NewBox(make([]byte, 32))
	cp, err := controlplane.OpenSQLite(filepath.Join(t.TempDir(), "db.sqlite"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer cp.Close()
	ctx := context.Background()
	save := func(identity string, prio int) string {
		id, _, err := cp.SaveSignIn(ctx, controlplane.SaveSignInParams{Priority: prio, SignedIn: controlplane.SignedIn{
			Agent: "codex", Identity: identity, Credentials: map[string][]byte{".codex/auth.json": []byte(`old`)}}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	revoked, good := save("a", 500), save("b", 100) // the revoked one is leased first
	cfg := config.DefaultServer()
	cfg.DataDir = t.TempDir() // never the developer's own
	cfg.QuotaAfterUse = "off" // a test that wants it turns it on
	cfg.Sandbox.Engine = "none"
	g, err := NewGateway(cfg, cp)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	g.SetRenewer(func(ctx context.Context, s controlplane.StoredSignIn) (map[string][]byte, error) {
		if s.ID == revoked {
			return nil, &controlplane.Refused{Msg: "invalid_grant"}
		}
		return map[string][]byte{".codex/auth.json": []byte(`renewed`)}, nil
	})
	uid, key, _ := cp.CreateUser(ctx, "u", []string{"codex"}, 0)
	_ = uid
	p, err := cp.Authenticate(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := g.acquire(ctx, controlplane.LeaseRequest{Principal: p, Agent: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	if lease.AccountID != good || string(lease.Credentials[".codex/auth.json"]) != "renewed" {
		t.Fatalf("lease = %s %q, want %s with the renewed sign-in", lease.AccountID, lease.Credentials[".codex/auth.json"], good)
	}
	list, _ := cp.ListAccounts(ctx)
	for _, a := range list {
		if a.ID == revoked && (a.Status != "disabled" || a.ActiveLeases != 0) {
			t.Fatalf("revoked account = %+v", a)
		}
	}
}
