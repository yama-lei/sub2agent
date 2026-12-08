package proto

import (
	"strings"
	"testing"
)

func TestValidSessionIDRejectsFlagsAndTraversal(t *testing.T) {
	good := []string{
		"0b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a",
		"019a2b3c-4d5e-7f60-8a9b-0c1d2e3f4a5b",
		"a1b2c3d4e5f6a1b2c3d4e5f6",
		"ses_1234.v2",
		"rollout-2026-12-08T10-00-00-019a2b3c",
	}
	bad := []string{
		"",
		"--dangerously-bypass-approvals-and-sandbox",
		"-c",
		"../../.bashrc",
		"a..b",
		".hidden",
		"a/b",
		`a\b`,
		"a b",
		"a\x00b",
		"a\nb",
		strings.Repeat("a", 129),
	}
	for _, s := range good {
		if err := ValidSessionID(s); err != nil {
			t.Errorf("ValidSessionID(%q) = %v, want ok", s, err)
		}
	}
	for _, s := range bad {
		if err := ValidSessionID(s); err == nil {
			t.Errorf("ValidSessionID(%q) accepted", s)
		}
	}
}

func TestValidModelRejectsFlags(t *testing.T) {
	good := []string{
		"claude-opus-4-6[1m]", "sonnet", "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
		"gpt-5.1-codex", "openai/gpt-5", "claude-3-5-sonnet@20240620", "gemini-2.5-pro",
	}
	bad := []string{"", "--model", "-m", "a b", "x;rm -rf /", "../x", "a\nb", strings.Repeat("m", 201)}
	for _, s := range good {
		if err := ValidModel(s); err != nil {
			t.Errorf("ValidModel(%q) = %v, want ok", s, err)
		}
	}
	for _, s := range bad {
		if err := ValidModel(s); err == nil {
			t.Errorf("ValidModel(%q) accepted", s)
		}
	}
}

func TestValidAgentName(t *testing.T) {
	for _, s := range []string{"claude", "codex", "pi", "agy", "opencode", "my-agent", "fakeagent", "a1_b"} {
		if err := ValidAgentName(s); err != nil {
			t.Errorf("ValidAgentName(%q) = %v", s, err)
		}
	}
	for _, s := range []string{"", "Claude", "../x", "1x", "-x", "a/b", "a.b", strings.Repeat("a", 33)} {
		if err := ValidAgentName(s); err == nil {
			t.Errorf("ValidAgentName(%q) accepted", s)
		}
	}
}

func TestValidSubpath(t *testing.T) {
	good := []string{
		"subagents/agent-a1b2c3.jsonl",
		"subagents/agent-a1b2c3.meta.json",
		"x.jsonl",
		"a/b/c/d.jsonl",
	}
	bad := []string{
		"", "../x.jsonl", "a/../../x.jsonl", "/etc/passwd.json", `a\b.jsonl`, "a//b.jsonl",
		"./a.jsonl", "a/./b.jsonl", "a/b/c/d/e.jsonl", "subagents/x.sh", "subagents/.x.jsonl",
		"subagents/", "a\x00.jsonl", "a/b.jsonl/", strings.Repeat("a/", 300) + "x.jsonl",
	}
	for _, s := range good {
		if err := ValidSubpath(s); err != nil {
			t.Errorf("ValidSubpath(%q) = %v, want ok", s, err)
		}
	}
	for _, s := range bad {
		if err := ValidSubpath(s); err == nil {
			t.Errorf("ValidSubpath(%q) accepted", s)
		}
	}
}

func TestValidClientPath(t *testing.T) {
	for _, s := range []string{"/home/a/proj", "/", `C:\Users\a\proj`, "c:/x", `\\server\share\x`} {
		if err := ValidClientPath(s); err != nil {
			t.Errorf("ValidClientPath(%q) = %v", s, err)
		}
	}
	for _, s := range []string{"", "rel/path", "/a\nb", "/a\x1bb", "/" + strings.Repeat("a", 5000)} {
		if err := ValidClientPath(s); err == nil {
			t.Errorf("ValidClientPath(%q) accepted", s)
		}
	}
}
