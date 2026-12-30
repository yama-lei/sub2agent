// Package syncpolicy decides what of a client's project sync may reach the
// server's shadow workspace. The client uses it to choose what to send; the
// server applies it again to whatever arrives, because a modified client can
// send anything. Everything that reaches the shadow is read by a CLI that runs
// next to the leased account credential, so the rules are allowlists:
// unknown paths, settings keys and frontmatter keys are dropped, and syntax
// that makes the CLI read files or run commands on the harness is defused.
package syncpolicy

import (
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxFileBytes bounds every synced file on both sides.
const MaxFileBytes = 512 << 10

// zwsp is inserted after a trigger character so the CLI no longer parses the
// construct, while the model still reads the text.
const (
	zwsp     = "​"
	zwspRune = '\u200b'
)

// promptDirs are the only places a synced workflow file may land, with the
// extension each accepts. Settings files, MCP configs, hooks, plugins and
// extensions are deliberately absent: the server writes those itself.
var promptDirs = []struct{ prefix, ext string }{
	{".claude/commands/", ".md"},
	{".claude/agents/", ".md"},
	{".claude/rules/", ".md"},
	{".codex/prompts/", ".md"},
	{".gemini/commands/", ".toml"},
}

// skillRoots are the directories whose immediate children may be skills.
var skillRoots = []string{".claude/skills/", ".agents/skills/", ".codex/skills/"}

// ExtraFileDirs lists the client-side roots to collect workflow files from.
func ExtraFileDirs() []string {
	out := make([]string, len(promptDirs))
	for i, d := range promptDirs {
		out[i] = strings.TrimSuffix(d.prefix, "/")
	}
	return out
}

// SkillRoots lists the client-side roots to collect skills from.
func SkillRoots() []string {
	out := make([]string, len(skillRoots))
	for i, r := range skillRoots {
		out[i] = strings.TrimSuffix(r, "/")
	}
	return out
}

// CleanRel returns rel as a clean slash path that stays inside its root, or
// false for absolute paths, traversal, backslashes, NUL or empty segments.
func CleanRel(rel string) (string, bool) {
	if rel == "" || len(rel) > 512 || strings.ContainsAny(rel, "\\\x00") || !utf8.ValidString(rel) {
		return "", false
	}
	if strings.HasPrefix(rel, "/") {
		return "", false
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
		for _, r := range seg {
			if unicode.IsControl(r) {
				return "", false
			}
		}
	}
	c := path.Clean(rel)
	if c != rel {
		return "", false
	}
	return c, true
}

// ExtraFileAllowed reports whether a synced workflow file may be written to
// rel inside the shadow, returning the cleaned path.
func ExtraFileAllowed(rel string) (string, bool) {
	c, ok := CleanRel(rel)
	if !ok || strings.Count(c, "/") > 8 {
		return "", false
	}
	for _, d := range promptDirs {
		if strings.HasPrefix(c, d.prefix) && strings.HasSuffix(c, d.ext) && len(c) > len(d.prefix)+len(d.ext) {
			return c, true
		}
	}
	return "", false
}

// SkillDirAllowed reports whether dir names one skill directly under a known
// skill root (e.g. ".claude/skills/review"), returning the cleaned path.
func SkillDirAllowed(dir string) (string, bool) {
	c, ok := CleanRel(dir)
	if !ok {
		return "", false
	}
	for _, r := range skillRoots {
		if strings.HasPrefix(c, r) && !strings.Contains(c[len(r):], "/") && len(c) > len(r) {
			return c, true
		}
	}
	return "", false
}

// isSpace reports whether r is whitespace to Go or to JavaScript, whose \s
// also matches the byte order mark.
func isSpace(r rune) bool { return unicode.IsSpace(r) || r == '\ufeff' }

// isWordByte is limited to ASCII so that the Rust client, with other Unicode
// tables, gives the same output.
func isWordByte(r rune) bool {
	return '0' <= r && r <= '9' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z'
}

// NeutralizeImports defuses `@path` file references so a CLI never inlines a
// harness file (for example the account credential) into the model context.
// An `@` that has text after it and no ASCII letter or digit before it becomes
// ZWSP @ ZWSP. Claude Code only imports an `@` after whitespace or at the
// start of a Markdown text token, and a token may start after any markup
// (`**@x**`, a code span, an escape), so listing the characters that may
// come before it would miss some. The trailing ZWSP breaks parsers that look
// at the path alone. A ZWSP after the `@` alone is not enough: "​.." is an
// ordinary directory name that a following "../" cancels, so a relative path
// would still escape. E-mail addresses and versions (pkg@1.2) are left alone,
// and applying the function twice changes nothing more.
func NeutralizeImports(s string) string {
	if !strings.Contains(s, "@") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 32)
	prev := rune(-1)
	for i, r := range s {
		if r == '@' && !isWordByte(prev) {
			rest := s[i+1:]
			next, size := utf8.DecodeRuneInString(rest)
			// U+0085 is whitespace to Go but part of a path to JavaScript.
			hasPath := size > 0 && (!isSpace(next) || next == '\u0085')
			if hasPath && !(prev == zwspRune && strings.HasPrefix(rest, zwsp)) {
				b.WriteString(zwsp + "@" + zwsp)
				prev = r
				continue
			}
		}
		b.WriteRune(r)
		prev = r
	}
	return b.String()
}

// neutralizeShell defuses the inline-shell forms CLIs expand when a command
// or skill runs: Claude Code's !`cmd` and Gemini CLI's !{cmd} and @{path}.
func neutralizeShell(s string) string {
	r := strings.NewReplacer("!`", "!"+zwsp+"`", "!{", "!"+zwsp+"{", "@{", "@"+zwsp+"{")
	return r.Replace(s)
}

// frontmatterKeys are the YAML frontmatter keys a synced command, agent, rule
// or skill may keep. Keys that run code or reach outside the session (hooks,
// mcpServers), widen permissions (permissionMode) or persist state (memory)
// are dropped, and so is every key not listed.
var frontmatterKeys = map[string]bool{
	"name": true, "description": true, "argument-hint": true, "model": true,
	"tools": true, "disallowedTools": true, "allowed-tools": true, "color": true,
	"context": true, "agent": true, "user-invocable": true,
	"disable-model-invocation": true, "paths": true, "globs": true, "skills": true,
	"effort": true, "when_to_use": true, "license": true, "metadata": true,
	"version": true,
}

var fmKeyRe = regexp.MustCompile(`^["']?([A-Za-z0-9_-]+)["']?\s*:`)

// lineBreakRe matches what ends a line to some YAML parser.
var lineBreakRe = regexp.MustCompile("\r\n|[\n\r\u0085\u2028\u2029]")

// splitLines cuts s into lines that keep their ending.
func splitLines(s string) []string {
	var out []string
	from := 0
	for _, m := range lineBreakRe.FindAllStringIndex(s, -1) {
		out = append(out, s[from:m[1]])
		from = m[1]
	}
	return append(out, s[from:])
}

// plainEnding replaces a line ending only some parsers know with "\n".
func plainEnding(ln string) string {
	m := lineBreakRe.FindStringIndex(ln)
	if m == nil || ln[m[0]:] == "\r\n" {
		return ln
	}
	return ln[:m[0]] + "\n"
}

// filterFrontmatter drops disallowed top-level keys (and their nested lines)
// from a leading `---` YAML block. Content without frontmatter is unchanged.
//
// CLIs disagree on what a block is. Claude Code alone has several patterns,
// the loosest being /^---\s*\n([\s\S]*?)---\s*\n?/ after a byte order mark.
// So anything some parser might take for a block is filtered, and the result
// has an end every parser sees.
func filterFrontmatter(s string) string {
	lead := len(s) - len(strings.TrimLeftFunc(s, isSpace))
	if !strings.HasPrefix(s[lead:], "---") {
		return s
	}
	lines := splitLines(s[lead:])
	if strings.TrimFunc(lines[0], isSpace) != "---" {
		return s
	}
	isEnd := func(ln string) bool { return strings.TrimRight(plainEnding(ln), " \t\r\n") == "---" }
	end, dashes := -1, -1
	for i, ln := range lines[1:] {
		if isEnd(ln) {
			end = i + 1
			break
		}
		if dashes < 0 && strings.Contains(ln, "---") {
			dashes = i + 1
		}
	}
	tail := ""
	if end < 0 {
		if dashes < 0 {
			return s // no parser finds an end
		}
		// Only the loosest pattern finds one, and in the middle of a line.
		end, tail = dashes, "---\n"
	}

	var kept strings.Builder
	// Until the first allowed key, indented lines may be the top level.
	dropping := true
	for _, ln := range lines[1:end] {
		ln = plainEnding(ln)
		switch {
		case strings.HasPrefix(ln, "---"):
			dropping = true // a new YAML document
		case strings.ContainsRune(" \t-#\r\n", rune(ln[0])):
			// Blank, indented, list and comment lines go with the key before.
		default:
			m := fmKeyRe.FindStringSubmatch(ln)
			dropping = m == nil || !frontmatterKeys[m[1]]
		}
		if !dropping {
			kept.WriteString(ln)
		}
	}
	if kept.Len() == 0 {
		// Some patterns want a line between the two `---`, and would
		// otherwise go on to the next `---` in the body.
		kept.WriteString("\n")
	}
	if tail == "" {
		tail = plainEnding(lines[end])
		end++
	}
	return s[:lead] + plainEnding(lines[0]) + kept.String() + tail + strings.Join(lines[end:], "")
}

// SanitizePromptFile prepares a synced command, agent, rule or skill file for
// the shadow: frontmatter allowlist for Markdown, then inline shell and file
// references defused.
func SanitizePromptFile(rel, content string) string {
	if strings.HasSuffix(rel, ".md") {
		content = filterFrontmatter(content)
		content = NeutralizeImports(content)
	}
	return neutralizeShell(content)
}

// SanitizeInstructions prepares text that ends up in the shadow memory files
// (CLAUDE.md, AGENTS.md): synced project instructions, git status and the
// client-reported paths in the session header. Memory files do not run
// inline shell today; defusing it anyway keeps one rule for all synced text.
func SanitizeInstructions(content string) string {
	return neutralizeShell(NeutralizeImports(content))
}
