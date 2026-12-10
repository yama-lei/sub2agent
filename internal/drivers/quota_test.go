package drivers

import (
	"os"
	"slices"
	"testing"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// Fixtures are real answers: claude 2.1.341's `-p /usage` and agy 1.5.28's
// `usage --json`, captured 2026-12-10.

func TestClaudeUsageAnswerGivesItsWindows(t *testing.T) {
	out, err := os.ReadFile("testdata/claude-usage.json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseClaudeQuota(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []proto.QuotaWindow{
		{Name: "5h", UsedPercent: 28, ResetsAt: 1796920199},
		{Name: "weekly", UsedPercent: 51, ResetsAt: 1797364799},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestClaudeUsageErrorsAreSaid(t *testing.T) {
	_, err := ParseClaudeQuota([]byte(`[{"type":"result","is_error":true,"result":"Not logged in · Please run /login"}]`))
	if err == nil || err.Error() != "Claude Code: Not logged in · Please run /login" {
		t.Fatalf("err = %v", err)
	}
	// A plan with no meters reports an empty list: no windows, no error.
	got, err := ParseClaudeQuota([]byte(`[{"type":"assistant","usage_report":{"rate_limits":{"limits":[]}}},{"type":"result","result":"ok"}]`))
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("no meters: %+v %v", got, err)
	}
	if _, err := ParseClaudeQuota([]byte(`[{"type":"result","result":"/usage is unavailable"}]`)); err == nil {
		t.Fatal("an answer with no report read as no limits")
	}
}

func TestAgyUsageAnswerGivesEachGroupsWindows(t *testing.T) {
	out, err := os.ReadFile("testdata/agy-usage.json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseAgyQuota(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []proto.QuotaWindow{
		{Group: "Gemini Models", Name: "weekly", UsedPercent: 99.6, ResetsAt: 1797147099},
		{Group: "Gemini Models", Name: "5h", UsedPercent: 0, ResetsAt: 1796922580},
		{Group: "Claude and GPT models", Name: "weekly", UsedPercent: 50, ResetsAt: 1797500757},
		{Group: "Claude and GPT models", Name: "5h", UsedPercent: 100, ResetsAt: 1796913957},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if _, err := ParseAgyQuota([]byte(`{"status":"ERROR","response":"not signed in"}`)); err == nil || err.Error() != "agy usage: not signed in" {
		t.Fatalf("err = %v", err)
	}
}

func TestQuotaReadsRunNoModelTurnExceptCodexPing(t *testing.T) {
	c, _ := QuotaSpec("claude", "", "/h", "/w", false)
	if !slices.Contains(c.Args, "/usage") || !slices.Contains(c.Args, "--no-session-persistence") || c.Env["CLAUDE_CONFIG_DIR"] != "/h/.claude" {
		t.Fatalf("claude: %+v", c)
	}
	a, _ := QuotaSpec("agy", "/opt/agy/agy", "/h", "/w", false)
	if a.Binary != "/opt/agy/agy" || !slices.Equal(a.Args, []string{"usage", "--json"}) {
		t.Fatalf("agy: %+v", a)
	}
	x, _ := QuotaSpec("codex", "", "/h", "/w", false)
	i := slices.Index(x.Args, "--model")
	if x.Args[0] != "exec" || i < 0 || x.Args[i+1] != QuotaPingModel || !slices.Contains(x.Args, "shell_tool") {
		t.Fatalf("codex: %+v", x)
	}
	if _, err := QuotaSpec("pi", "", "/h", "/w", false); err == nil {
		t.Fatal("pi has a quota read")
	}
}
