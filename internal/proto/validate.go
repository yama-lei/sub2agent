package proto

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Every identifier that crosses the wire and later becomes part of a file path
// or a CLI argv slot must pass one of these validators. Invalid input is
// rejected, never repaired: a repaired identifier still names something the
// peer did not ask for. Both sides run them; neither trusts the other's checks.

var (
	sessionIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	modelRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+\[\]-]{0,199}$`)
	agentRe     = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	pathElemRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

const (
	// MaxSubpathElems bounds nested transcript files (e.g. <sid>/subagents/x.jsonl).
	MaxSubpathElems = 4
	maxSubpathLen   = 512
	// MaxClientPathLen bounds client paths carried in hello (cwd, home).
	MaxClientPathLen = 4096
)

// ValidSessionID accepts vendor session and resume IDs (UUIDs, hex, slugs).
// The leading alphanumeric keeps an ID from ever parsing as a CLI flag.
func ValidSessionID(s string) error {
	if !sessionIDRe.MatchString(s) || strings.Contains(s, "..") {
		return fmt.Errorf("invalid session id %s", quoteShort(s))
	}
	return nil
}

// ValidModel accepts vendor model names such as "claude-opus-4-6[1m]",
// "us.anthropic.claude-sonnet-4-5:0", "gpt-5.1-codex" or "openai/gpt-5".
func ValidModel(s string) error {
	if !modelRe.MatchString(s) || strings.Contains(s, "..") {
		return fmt.Errorf("invalid model %s", quoteShort(s))
	}
	return nil
}

// ValidAgentName accepts lowercase agent identifiers ("claude", "codex", "my-agent").
func ValidAgentName(s string) error {
	if !agentRe.MatchString(s) {
		return fmt.Errorf("invalid agent name %s", quoteShort(s))
	}
	return nil
}

// ValidSubpath accepts a relative, slash-separated transcript file path below
// a session folder, e.g. "subagents/agent-a1b2.jsonl". Absolute paths,
// backslashes, dot elements and non-transcript extensions are rejected.
func ValidSubpath(s string) error {
	bad := func(why string) error { return fmt.Errorf("invalid transcript subpath %s: %s", quoteShort(s), why) }
	if s == "" {
		return bad("empty")
	}
	if len(s) > maxSubpathLen {
		return bad("too long")
	}
	if strings.ContainsAny(s, "\\\x00") || strings.HasPrefix(s, "/") {
		return bad("not a relative slash path")
	}
	elems := strings.Split(s, "/")
	if len(elems) > MaxSubpathElems {
		return bad("too deep")
	}
	for _, e := range elems {
		if !pathElemRe.MatchString(e) || strings.Contains(e, "..") {
			return bad("bad element")
		}
	}
	if path.Clean(s) != s {
		return bad("not clean")
	}
	switch path.Ext(s) {
	case ".jsonl", ".json":
		return nil
	}
	return bad("not a transcript file")
}

// ValidClientPath checks a client-reported absolute path (hello cwd/home). It
// does not decide whether the path is usable on the server, only that it is
// well-formed: bounded, free of control characters and not relative.
func ValidClientPath(p string) error {
	if p == "" {
		return fmt.Errorf("empty path")
	}
	if len(p) > MaxClientPathLen {
		return fmt.Errorf("path too long (%d bytes)", len(p))
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("path %s contains control characters", quoteShort(p))
		}
	}
	if !(strings.HasPrefix(p, "/") || isWindowsAbs(p)) {
		return fmt.Errorf("path %s is not absolute", quoteShort(p))
	}
	return nil
}

func isWindowsAbs(p string) bool {
	if strings.HasPrefix(p, `\\`) {
		return true
	}
	return len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') &&
		((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z'))
}

func quoteShort(s string) string {
	if len(s) > 80 {
		s = s[:80] + "…"
	}
	return fmt.Sprintf("%q", s)
}
