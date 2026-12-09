package controlplane

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/bayma888/sub2agent/internal/crypto"
)

// A key made before keys were kept (hash only) still works but can't be
// shown again; its owner is told to make a new one.
func TestKeyMadeBeforeKeysWereKeptCannotBeRevealed(t *testing.T) {
	box, _ := crypto.NewBox(make([]byte, 32))
	p, err := OpenSQLite(filepath.Join(t.TempDir(), "db.sqlite"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx := context.Background()
	uid, raw, err := p.CreateUser(ctx, "old", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.db.Exec(`UPDATE api_keys SET key_enc = NULL`); err != nil {
		t.Fatal(err)
	}
	keys, err := p.ListKeys(ctx, uid)
	if err != nil || len(keys) != 1 || keys[0].Revealable {
		t.Fatalf("keys = %+v %v", keys, err)
	}
	if _, err := p.RevealKey(ctx, uid, keys[0].ID); !errors.Is(err, ErrKeyNotStored) {
		t.Fatalf("reveal = %v", err)
	}
	if _, err := p.Authenticate(ctx, raw); err != nil {
		t.Fatalf("the old key stopped working: %v", err)
	}
	if _, _, err := p.CreateKey(ctx, "nobody", "x"); err == nil {
		t.Fatal("made a key for no user")
	}
}
