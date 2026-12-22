package peer

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Base64 made the frame larger than the 32 MiB the server reads, and it
// dropped the connection.
func TestAttachmentTooLargeForAFrameIsNotStaged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.png")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 49<<19); err != nil { // 24.5 MiB
		t.Fatal(err)
	}
	paste := []byte("\x1b[200~" + path + "\x1b[201~")
	out := RewriteBracketedPaste(paste, func(string) (string, error) { return "/remote.png", nil })
	if !bytes.Equal(out, paste) {
		t.Errorf("staged: %q", out)
	}
}

// The same happened with a large picture on the clipboard.
func TestClipboardTooLargeForAFrameIsEmpty(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("replaces the Linux clipboard programs")
	}
	dir := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nexec /usr/bin/head -c %d /dev/zero\n", 49<<19)
	if err := os.WriteFile(filepath.Join(dir, "wl-paste"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if mime, data, empty := ReadLocalClipboard([]string{"image/png"}); !empty {
		t.Errorf("sent %d bytes of %s", len(data), mime)
	}
}
