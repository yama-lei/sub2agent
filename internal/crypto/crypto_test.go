package crypto

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAPIKeyAndBox(t *testing.T) {
	raw, prefix, hash, err := GenerateAPIKey()
	if err != nil {
		t.Fatalf("GenerateAPIKey: %v", err)
	}
	if !strings.HasPrefix(raw, "sub_k_") || !strings.HasPrefix(raw, prefix) {
		t.Fatalf("unexpected key=%q prefix=%q", raw, prefix)
	}
	if HashAPIKey(raw) != hash || len(hash) != 64 {
		t.Fatalf("hash mismatch: %q", hash)
	}

	keyPath := filepath.Join(t.TempDir(), "master.key")
	box1, err := LoadOrCreateMasterKey("", keyPath)
	if err != nil {
		t.Fatalf("create master key: %v", err)
	}
	fi, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat keyfile: %v", err)
	}
	// On Windows, os.Stat reports the read-only bit, and access is
	// governed by ACLs. The mode assertion applies to Unix key files.
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 keyfile, got %o", fi.Mode().Perm())
	}
	box2, err := LoadOrCreateMasterKey("", keyPath)
	if err != nil {
		t.Fatalf("reload master key: %v", err)
	}

	plain := []byte("socks5://user:s3cr3t@1.2.3.4:1080")
	sealed, err := box1.Seal(plain)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if bytes.Contains(sealed, []byte("s3cr3t")) {
		t.Fatal("ciphertext leaked plaintext")
	}
	got, err := box2.Open(sealed)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("got %q, want %q", got, plain)
	}
}
