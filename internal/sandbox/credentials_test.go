package sandbox

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestReadCredentialRefusesPlantedFiles: the CLI owns its HOME and can put
// a FIFO (which would hang a plain read), a hard link to another file, or a
// symlinked directory where its credential was.
func TestReadCredentialRefusesPlantedFiles(t *testing.T) {
	home := t.TempDir()
	other := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(home, "d"), 0o700))
	must(os.WriteFile(filepath.Join(home, "d", "ok.json"), []byte(`{}`), 0o600))
	must(syscall.Mkfifo(filepath.Join(home, "d", "fifo.json"), 0o600))
	must(os.WriteFile(filepath.Join(other, "x.json"), []byte(`{"host":1}`), 0o600))
	must(os.Link(filepath.Join(other, "x.json"), filepath.Join(home, "d", "hard.json")))
	must(os.Symlink(other, filepath.Join(home, "link")))

	if b, err := ReadCredential(home, "d/ok.json"); err != nil || string(b) != `{}` {
		t.Fatalf("plain file: %q %v", b, err)
	}
	for _, rel := range []string{"d/fifo.json", "d/hard.json", "link/x.json", "../x.json", "d//ok.json"} {
		done := make(chan error, 1)
		go func() { _, err := ReadCredential(home, rel); done <- err }()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s was read", rel)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s blocked", rel)
		}
	}
}
