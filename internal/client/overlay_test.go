package client

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bayma888/sub2agent/internal/tools"
)

func TestOverlayPrimaryAndAltScreenRestore(t *testing.T) {
	var out bytes.Buffer
	bounced := false
	ov := NewOverlay(&out, func() { bounced = true })

	// 1. Primary screen (like Claude Code) -> uses alt-screen swap, no resize bounce needed.
	ov.WritePTY([]byte("claude prompt> "))
	done := make(chan tools.ApprovalAction, 1)
	go func() {
		act, _ := ov.Prompt(context.Background(), tools.PromptRequest{
			Tool:          "Bash",
			Command:       "go test ./...",
			CommandPrefix: "go test",
		})
		done <- act
	}()
	// Wait briefly for Prompt to become active, then buffer PTY bytes and press 'a'.
	time.Sleep(25 * time.Millisecond)
	ov.WritePTY([]byte("DELAYED_PTY"))
	if !ov.FeedKey([]byte{'a'}) {
		t.Fatal("expected FeedKey to consume keypress while prompting")
	}
	if act := <-done; act != tools.ApprovePrefix {
		t.Fatalf("expected ApprovePrefix, got %s", act)
	}
	if bounced {
		t.Fatal("did not expect resize bounce for primary-screen CLI")
	}
	if !strings.Contains(out.String(), enterAltScreen) || !strings.Contains(out.String(), exitAltScreen) || !strings.Contains(out.String(), "DELAYED_PTY") {
		t.Fatalf("unexpected primary-screen output: %q", out.String())
	}

	// 2. Alternate screen (like Codex) -> triggers SIGWINCH resize bounce on exit.
	ov.WritePTY([]byte(enterAltScreen + "codex tui"))
	go func() {
		act, _ := ov.Prompt(context.Background(), tools.PromptRequest{Tool: "Edit", Path: "main.go", IsEdit: true})
		done <- act
	}()
	time.Sleep(25 * time.Millisecond)
	if !ov.FeedKey([]byte{'e'}) {
		t.Fatal("expected FeedKey to consume keypress")
	}
	if act := <-done; act != tools.ApproveAcceptEdits {
		t.Fatalf("expected ApproveAcceptEdits, got %s", act)
	}
	if !bounced {
		t.Fatal("expected resize bounce when remote is already in alt-screen")
	}
}

func TestRewriteBracketedPasteStagesLocalImage(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "my screenshot.png")
	_ = os.WriteFile(img, []byte("FAKEPNG"), 0o644)

	pasted := []byte("\x1b[200~'" + img + "'\x1b[201~")
	got := RewriteBracketedPaste(pasted, func(localPath string) (string, error) {
		if localPath != img {
			t.Fatalf("unexpected localPath: %q", localPath)
		}
		return "/tmp/s2a-attach/1234-my screenshot.png", nil
	})
	want := "\x1b[200~/tmp/s2a-attach/1234-my screenshot.png\x1b[201~"
	if string(got) != want {
		t.Fatalf("got %q, want %q", string(got), want)
	}
}
