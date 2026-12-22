package tools

import (
	"strings"
	"testing"
)

func TestSanitizeToolName(t *testing.T) {
	if got := SanitizeToolName("Read"); got != "Read" {
		t.Fatalf("plain name changed: %q", got)
	}
	if got := SanitizeToolName("mcp_tool-1"); got != "mcp_tool-1" {
		t.Fatalf("safe name changed: %q", got)
	}
	dot := SanitizeToolName("fs.read")
	slash := SanitizeToolName("fs/read")
	under := SanitizeToolName("fs_read")
	if dot == slash || dot == under || slash == under {
		t.Fatalf("collision detected: dot=%q slash=%q under=%q", dot, slash, under)
	}
	long := strings.Repeat("a", 80)
	gotLong := SanitizeToolName(long)
	if len(gotLong) > MaxMCPToolNameLen {
		t.Fatalf("expected len <= %d, got %d (%q)", MaxMCPToolNameLen, len(gotLong), gotLong)
	}
	if SanitizeToolName(long) != gotLong {
		t.Fatal("SanitizeToolName must be deterministic")
	}
}
