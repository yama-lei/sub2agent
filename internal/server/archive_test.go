package server

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/yama-lei/sub2agent/internal/crypto"
)

func testBox(t *testing.T) *crypto.Box {
	t.Helper()
	b, err := crypto.NewBox(bytes.Repeat([]byte{7}, crypto.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeArchive(t *testing.T, box *crypto.Box, path, name string, parts ...string) {
	t.Helper()
	var enc, plain int64
	for _, p := range parts {
		var err error
		if enc, err = appendArchive(box, path, name, enc, plain, []byte(p)); err != nil {
			t.Fatal(err)
		}
		plain += int64(len(p))
	}
}

// A record changed on disk, or moved to another file or offset, must not
// decrypt into a transcript that is then mounted and resumed.
func TestArchiveRecordTamperRejected(t *testing.T) {
	box := testBox(t)
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.enc"), filepath.Join(dir, "b.enc")
	writeArchive(t, box, a, "claude/p/a", "line 1\n", "line 2\n")
	writeArchive(t, box, b, "claude/p/b", "other\n")

	if got, _, err := readArchive(box, a, "claude/p/a"); err != nil || string(got) != "line 1\nline 2\n" {
		t.Fatalf("intact archive: %q, %v", got, err)
	}
	raw, _ := os.ReadFile(a)

	flipped := append([]byte(nil), raw...)
	flipped[len(flipped)-1] ^= 1
	_ = os.WriteFile(a, flipped, 0o600)
	if _, _, err := readArchive(box, a, "claude/p/a"); !errors.Is(err, errArchiveCorrupt) {
		t.Fatalf("flipped byte: %v", err)
	}

	// Records swapped: each is bound to its offset.
	n1 := 4 + int(binary.BigEndian.Uint32(raw))
	swapped := append(append([]byte(nil), raw[n1:]...), raw[:n1]...)
	_ = os.WriteFile(a, swapped, 0o600)
	if _, _, err := readArchive(box, a, "claude/p/a"); !errors.Is(err, errArchiveCorrupt) {
		t.Fatalf("swapped records: %v", err)
	}

	// Another file's archive under this name.
	if _, _, err := readArchive(box, b, "claude/p/a"); !errors.Is(err, errArchiveCorrupt) {
		t.Fatalf("moved file: %v", err)
	}
}

// A server stopped mid-write leaves a torn last record: it is left out,
// and the next append replaces it.
func TestArchiveTornRecordOverwritten(t *testing.T) {
	box := testBox(t)
	p := filepath.Join(t.TempDir(), "a.enc")
	writeArchive(t, box, p, "n", "line 1\n", "line 2\n")
	raw, _ := os.ReadFile(p)
	_ = os.WriteFile(p, raw[:len(raw)-5], 0o600)
	got, enc, err := readArchive(box, p, "n")
	if err != nil || string(got) != "line 1\n" {
		t.Fatalf("torn archive: %q, %v", got, err)
	}
	if _, err := appendArchive(box, p, "n", enc, int64(len(got)), []byte("line 3\n")); err != nil {
		t.Fatal(err)
	}
	if got, _, err := readArchive(box, p, "n"); err != nil || string(got) != "line 1\nline 3\n" {
		t.Fatalf("after append: %q, %v", got, err)
	}
}

func TestPathMapRewritesWholePathElementsOnly(t *testing.T) {
	m := newPathMap([2]string{"/tmp/s/workspace", `C:\Users\me\proj`}, [2]string{"/tmp/s/home", `C:\Users\me`})
	in := `{"cwd":"/tmp/s/workspace","f":"/tmp/s/workspace/a.go","h":"/tmp/s/home/.claude","x":"/tmp/s/workspace2"}`
	want := `{"cwd":"C:\\Users\\me\\proj","f":"C:\\Users\\me\\proj/a.go","h":"C:\\Users\\me/.claude","x":"/tmp/s/workspace2"}`
	if got := m.apply(in); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}
