package drivers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bayma888/sub2agent/internal/proto"
)

func TestClaudeAndCodexDriversPrepare(t *testing.T) {
	shadow := t.TempDir()
	home := t.TempDir()

	cd := Lookup("claude", nil)
	spec, err := cd.Prepare(PrepareInput{
		ShadowDir:    shadow,
		AccountHome:  home,
		MCPCommand:   []string{"/usr/local/bin/sub2agentd", "_mcp-shim", "/tmp/cb", "/tmp/tools.json"},
		Model:        "claude-sonnet-4-6",
		Mode:         proto.ModePTY,
		SafeSettings: map[string]any{"effortLevel": "high"},
		IsRoot:       true,
	})
	if err != nil {
		t.Fatalf("claude prepare: %v", err)
	}
	joined := strings.Join(spec.Args, " ")
	if !strings.Contains(joined, "--disallowedTools") || !strings.Contains(joined, "--allowedTools mcp__remote") {
		t.Fatalf("unexpected claude args: %s", joined)
	}
	if spec.Env["IS_SANDBOX"] != "1" || spec.Env["DISABLE_AUTOUPDATER"] != "1" {
		t.Fatalf("unexpected claude env: %+v", spec.Env)
	}
	if _, err := os.Stat(filepath.Join(shadow, "sub2agent-mcp.json")); err != nil {
		t.Fatalf("expected sub2agent-mcp.json: %v", err)
	}

	codex := Lookup("codex", nil)
	cspec, err := codex.Prepare(PrepareInput{
		ShadowDir:   shadow,
		AccountHome: home,
		MCPCommand:  []string{"/usr/local/bin/sub2agentd", "_mcp-shim", "/tmp/cb", "/tmp/tools.json"},
		Mode:        proto.ModePTY,
	})
	if err != nil {
		t.Fatalf("codex prepare: %v", err)
	}
	cjoined := strings.Join(cspec.Args, " ")
	if !strings.Contains(cjoined, `mcp_servers.remote.command=`) {
		t.Fatalf("unexpected codex args: %s", cjoined)
	}

	// Verify Tap creation and parsing.
	tap, tapEnv, err := NewTap()
	if err != nil {
		t.Fatalf("NewTap: %v", err)
	}
	defer tap.Close()
	if !strings.Contains(tapEnv["BUN_OPTIONS"], "--preload ") {
		t.Fatalf("unexpected BUN_OPTIONS: %q", tapEnv["BUN_OPTIONS"])
	}
	ev, ok := parseTapLine(`{"kind":"headers","status":429,"limits":{"retry-after":"30"}}`)
	if !ok || !ev.RateLimited {
		t.Fatalf("expected rate-limited event, got %+v ok=%v", ev, ok)
	}
}
