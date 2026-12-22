package server

import (
	"os"
	"path/filepath"
	"testing"
)

// A CLI owns its home: a link it leaves in its history folder must not make
// the server copy a host file into the kept history.
func TestKeptHistoryDoesNotFollowLinks(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	projects := filepath.Join(home, "projects", "p")
	if err := os.MkdirAll(projects, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projects, "a.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(projects, "leak.jsonl")); err != nil {
		t.Skip(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(home, "projects", "dir")); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := copyFiles(home, "projects", dst); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "p", "a.jsonl")); err != nil || string(got) != "{}\n" {
		t.Errorf("history not copied: %q %v", got, err)
	}
	for _, name := range []string{"p/leak.jsonl", "dir", "dir/secret"} {
		if _, err := os.Lstat(filepath.Join(dst, name)); err == nil {
			t.Errorf("%s was copied", name)
		}
	}
	// The history folder itself replaced by a link out of the home.
	other := t.TempDir()
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(other, "projects")); err != nil {
		t.Fatal(err)
	}
	dst = t.TempDir()
	_ = copyFiles(other, "projects", dst)
	if _, err := os.Stat(filepath.Join(dst, "secret")); err == nil {
		t.Error("a linked history folder was followed out of the home")
	}
}
