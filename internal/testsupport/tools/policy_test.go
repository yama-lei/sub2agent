package tools

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNewFileUnderShortWorkspaceNameUsesSameResolvedRoot(t *testing.T) {
	rt, root, _ := symlinkFixture(t)
	// Windows runner temp paths include an 8.3 name. Exercise a noncanonical
	// spelling even on Windows volumes without short names.
	if runtime.GOOS == "windows" {
		root = filepath.Join(filepath.Dir(root), strings.ToUpper(filepath.Base(root)))
		rt.Root = root
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(root, "new", "file.txt")
	if got, ok := RealPath(dst); !ok || got != filepath.Join(realRoot, "new", "file.txt") {
		t.Fatalf("new file resolved to %q, %v under %q", got, ok, realRoot)
	}
	if !rt.allowedDir(dst) || rt.allowedDir(filepath.Join(filepath.Dir(root), "other", "new.txt")) {
		t.Fatal("expected only the new file inside the workspace to be writable")
	}
}

func TestInsideDirAndSensitivePath(t *testing.T) {
	root := t.TempDir()
	if !InsideDir(root, "src/main.go") {
		t.Fatal("expected relative file inside root")
	}
	if !InsideDir(root, filepath.Join(root, "a", "b.txt")) {
		t.Fatal("expected nested file inside root")
	}
	if InsideDir(root, "../outside.txt") {
		t.Fatal("expected ../ escape to be rejected")
	}
	if InsideDir(root, filepath.Join(root, "..", "outside.txt")) {
		t.Fatal("expected resolved escape to be rejected")
	}

	home := t.TempDir()
	if !SensitivePath(home, filepath.Join(home, ".ssh", "id_ed25519")) {
		t.Fatal("expected ~/.ssh to be sensitive")
	}
	if !SensitivePath(home, filepath.Join(home, ".aws", "credentials")) {
		t.Fatal("expected ~/.aws to be sensitive")
	}
	if SensitivePath(home, filepath.Join(home, "projects", "app", "main.go")) {
		t.Fatal("expected normal project file not to be sensitive")
	}
}

// TestWindowsPathSpellingsThatEvadeTheGate pins names Windows opens as
// another path than the one the gate compares. It is a pure check, so it runs
// everywhere.
func TestWindowsPathSpellingsThatEvadeTheGate(t *testing.T) {
	for _, p := range []string{
		`\\?\C:\Users\u\.ssh\id_rsa`, `\\.\C:\Users\u\x`, `\\evil\share\x`, `//evil/share`,
		`C:\Users\u\.ssh.\id_rsa`, `C:\Users\u\.ssh \id_rsa`, `C:\Users\u\.ssh::$INDEX_ALLOCATION\id_rsa`,
		`C:\a\id_rsa:stream`, `C:rel`, `\rooted`,
	} {
		if !oddWindowsPath(p) {
			t.Errorf("%s passes", p)
		}
	}
	for _, p := range []string{`C:\Users\u\proj\main.go`, `C:\a\.env`, `C:\`, `D:/x/y`} {
		if oddWindowsPath(p) {
			t.Errorf("%s is refused", p)
		}
	}
}
