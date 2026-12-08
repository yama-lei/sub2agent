package tools

import (
	"path/filepath"
	"testing"
)

func TestCommandPrefix(t *testing.T) {
	cases := []struct {
		cmd  string
		want string
	}{
		{"go test ./...", "go test"},
		{"ls -la", "ls"},
		{"npm run build", "npm run"},
		{"go test && rm -rf /", ""},
		{"cat a | sh", ""},
		{"echo $(whoami)", ""},
		{"echo `id`", ""},
		{"echo hi > /etc/passwd", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := CommandPrefix(tc.cmd); got != tc.want {
			t.Errorf("CommandPrefix(%q) = %q, want %q", tc.cmd, got, tc.want)
		}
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
