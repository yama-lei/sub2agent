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

// login makes a login key of the user, syncing when pw is given.
func login(t *testing.T, p *SQLiteProvider, uid, pw string) (id, raw string) {
	t.Helper()
	id, raw, err := p.CreateKey(context.Background(), uid, "")
	if err != nil {
		t.Fatal(err)
	}
	if pw != "" {
		if err := p.EnableSync(context.Background(), uid, id, raw, pw); err != nil {
			t.Fatal(err)
		}
	}
	return id, raw
}

// archive opens the user's archive key with a login key.
func archive(t *testing.T, p *SQLiteProvider, uid, id, raw string) ([]byte, int) {
	t.Helper()
	dek, gen, err := p.TranscriptDEK(context.Background(), uid, id, raw)
	if err != nil || len(dek) != crypto.KeySize {
		t.Fatalf("archive key: %d bytes, %v", len(dek), err)
	}
	return dek, gen
}

// Logins share one archive; each opens it with its own key alone.
func TestLoginsShareOneArchive(t *testing.T) {
	p, uid := openTestProvider(t)
	ctx := context.Background()
	id1, raw1 := login(t, p, uid, "pw")
	id2, raw2 := login(t, p, uid, "pw")
	dek, gen := archive(t, p, uid, id1, raw1)
	dek2, gen2 := archive(t, p, uid, id2, raw2)
	if !bytes.Equal(dek, dek2) || gen != gen2 {
		t.Fatal("two logins opened two archives")
	}
	if _, _, err := p.TranscriptDEK(ctx, uid, id1, raw2); err == nil {
		t.Fatal("a login key opened another's copy")
	}
	id3, raw3 := login(t, p, uid, "")
	if _, _, err := p.TranscriptDEK(ctx, uid, id3, raw3); !errors.Is(err, ErrSyncOff) {
		t.Fatalf("a login without sync: %v", err)
	}
	if err := p.EnableSync(ctx, uid, id3, raw1, "pw"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("sync turned on with another key's secret: %v", err)
	}
}

// The server must not hold what opens the archive: a login key that syncs
// is kept as a hash only, also when sync is turned on later.
func TestSyncedLoginKeyIsNotStored(t *testing.T) {
	p, uid := openTestProvider(t)
	ctx := context.Background()
	id, raw := login(t, p, uid, "")
	if got, err := p.RevealKey(ctx, uid, id); err != nil || got != raw {
		t.Fatalf("reveal before sync: %v", err)
	}
	if err := p.EnableSync(ctx, uid, id, raw, "pw"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.RevealKey(ctx, uid, id); !errors.Is(err, ErrKeyNotStored) {
		t.Fatalf("reveal after sync: %v", err)
	}
	for _, k := range must(p.ListKeys(ctx, uid)) {
		if k.ID == id && (!k.Sync || k.Revealable) {
			t.Fatalf("listed as %+v", k)
		}
	}
	if pr, err := p.Authenticate(ctx, raw); err != nil || !pr.Sync {
		t.Fatalf("principal %+v, %v", pr, err)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestRevokedOrSwitchedOffLoginLosesTheArchive(t *testing.T) {
	p, uid := openTestProvider(t)
	ctx := context.Background()
	id1, raw1 := login(t, p, uid, "pw")
	id2, raw2 := login(t, p, uid, "pw")
	dek, _ := archive(t, p, uid, id1, raw1)
	if err := p.RevokeKey(ctx, uid, id1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.TranscriptDEK(ctx, uid, id1, raw1); err == nil {
		t.Fatal("a revoked login opened the archive")
	}
	var left string
	if err := p.db.QueryRow(`SELECT transcript_dek FROM api_keys WHERE id = ?`, id1).Scan(&left); err != nil || left != "" {
		t.Fatalf("a revoked login's copy stayed: %q %v", left, err)
	}
	if err := p.DisableSync(ctx, "someone else", id2); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("another user's switch: %v", err)
	}
	if err := p.DisableSync(ctx, uid, id2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.TranscriptDEK(ctx, uid, id2, raw2); !errors.Is(err, ErrSyncOff) {
		t.Fatalf("after switching off: %v", err)
	}
	// The password still opens it.
	if err := p.EnableSync(ctx, uid, id2, raw2, "pw"); err != nil {
		t.Fatal(err)
	}
	if again, _ := archive(t, p, uid, id2, raw2); !bytes.Equal(again, dek) {
		t.Fatal("switching off and on again started a new archive")
	}
}

// A password change leaves the logins alone, and the new password gives the
// archive to the next one.
func TestPasswordChangeKeepsTheArchive(t *testing.T) {
	p, uid := openTestProvider(t)
	id1, raw1 := login(t, p, uid, "old password")
	dek, _ := archive(t, p, uid, id1, raw1)
	if err := p.RewrapTranscriptKey(context.Background(), uid, "old password", "new password"); err != nil {
		t.Fatal(err)
	}
	if again, _ := archive(t, p, uid, id1, raw1); !bytes.Equal(again, dek) {
		t.Fatal("a signed-in login lost the archive")
	}
	id2, raw2 := login(t, p, uid, "new password")
	if again, _ := archive(t, p, uid, id2, raw2); !bytes.Equal(again, dek) {
		t.Fatal("the new password started a new archive")
	}
}

// After a reset the new password opens nothing by itself, so whoever reset
// it does not get the archive; a login that syncs hands it over.
func TestPasswordResetNeedsALoginThatSyncs(t *testing.T) {
	p, uid := openTestProvider(t)
	ctx := context.Background()
	id1, raw1 := login(t, p, uid, "forgotten")
	dek, gen := archive(t, p, uid, id1, raw1)
	if err := p.ResetTranscriptKey(ctx, uid); err != nil {
		t.Fatal(err)
	}
	id2, raw2 := login(t, p, uid, "")
	if err := p.EnableSync(ctx, uid, id2, raw2, "new"); !errors.Is(err, ErrSyncElsewhere) {
		t.Fatalf("the new password alone: %v", err)
	}
	if err := p.EnableSync(ctx, uid, id1, raw1, "new"); err != nil {
		t.Fatal(err)
	}
	if err := p.EnableSync(ctx, uid, id2, raw2, "new"); err != nil {
		t.Fatal(err)
	}
	if again, g := archive(t, p, uid, id2, raw2); !bytes.Equal(again, dek) || g != gen {
		t.Fatal("the archive did not survive the reset")
	}

	// With no such login left, a new archive starts.
	if err := p.ResetTranscriptKey(ctx, uid); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{id1, id2} {
		if err := p.RevokeKey(ctx, uid, id); err != nil {
			t.Fatal(err)
		}
	}
	id3, raw3 := login(t, p, uid, "new")
	if again, g := archive(t, p, uid, id3, raw3); bytes.Equal(again, dek) || g != gen+1 {
		t.Fatalf("want a new archive, got generation %d after %d", g, gen)
	}
}
