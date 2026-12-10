package controlplane

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/yama-lei/sub2agent/internal/crypto"
)

func openTestProvider(t *testing.T) (*SQLiteProvider, string) {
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
	uid, _, err := p.CreateUser(context.Background(), "u", []string{"claude"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return p, uid
}

// A password change in the portal must keep the archive readable under
// the new password, and the old password's key must stop opening it.
func TestPasswordChangeRewrapsTranscriptKey(t *testing.T) {
	p, uid := openTestProvider(t)
	ctx := context.Background()
	kek1, _ := p.TranscriptKEK(ctx, uid, "old password")
	dek, gen, err := p.TranscriptDEK(ctx, uid, kek1)
	if err != nil || len(dek) != crypto.KeySize {
		t.Fatalf("first key: %v", err)
	}
	if again, _, _ := p.TranscriptDEK(ctx, uid, kek1); !bytes.Equal(again, dek) {
		t.Fatal("archive key changed between sessions")
	}
	if err := p.RewrapTranscriptKey(ctx, uid, "old password", "new password"); err != nil {
		t.Fatal(err)
	}
	kek2, _ := p.TranscriptKEK(ctx, uid, "new password")
	dek2, gen2, err := p.TranscriptDEK(ctx, uid, kek2)
	if err != nil || !bytes.Equal(dek2, dek) || gen2 != gen {
		t.Fatalf("after rewrap: same key %v, gen %d->%d, %v", bytes.Equal(dek2, dek), gen, gen2, err)
	}
	if _, _, err := p.TranscriptDEK(ctx, uid, kek1); !errors.Is(err, ErrTranscriptKeyStale) {
		t.Fatalf("old password's key: %v, want stale", err)
	}
}

// A reset (password set without the old one) cannot rewrap: the archive
// starts over under a new generation.
func TestResetTranscriptKeyStartsANewGeneration(t *testing.T) {
	p, uid := openTestProvider(t)
	ctx := context.Background()
	kek, _ := p.TranscriptKEK(ctx, uid, "pw")
	dek, gen, _ := p.TranscriptDEK(ctx, uid, kek)
	if err := p.ResetTranscriptKey(ctx, uid); err != nil {
		t.Fatal(err)
	}
	dek2, gen2, err := p.TranscriptDEK(ctx, uid, kek)
	if err != nil || bytes.Equal(dek2, dek) || gen2 != gen+1 {
		t.Fatalf("after reset: new key %v, gen %d->%d, %v", !bytes.Equal(dek2, dek), gen, gen2, err)
	}
}
