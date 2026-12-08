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
const zwsp = "​"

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

// cleanRel returns rel as a clean slash path that stays inside its root, or
// false for absolute paths, traversal, backslashes, NUL or empty segments.
func cleanRel(rel string) (string, bool) {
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
	c, ok := cleanRel(rel)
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
	c, ok := cleanRel(dir)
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

// importOpeners are the characters after which an `@` starts a file
// reference (Claude Code and Gemini CLI memory imports, command mentions).
const importOpeners = "([{<\"'"

// NeutralizeImports defuses `@path` file references so a CLI never inlines a
// harness file (for example the account credential) into the model context.
// An `@` that starts a word and is followed by text becomes ZWSP @ ZWSP:
// Claude Code only imports an `@` preceded by whitespace or a line start,
// and the trailing ZWSP breaks parsers that look at the path alone. A ZWSP
// after the `@` alone is not enough: "​.." is an ordinary directory name
// that a following "../" cancels, so a relative path would still escape.
// E-mail addresses and scoped package names inside words are left alone, and
// applying the function twice changes nothing more.
func NeutralizeImports(s string) string {
	if !strings.Contains(s, "@") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 32)
	prev := rune(-1)
	for i, r := range s {
		if r == '@' && (prev == -1 || unicode.IsSpace(prev) || strings.ContainsRune(importOpeners, prev)) {
			if next, _ := utf8.DecodeRuneInString(s[i+1:]); next != utf8.RuneError && !unicode.IsSpace(next) {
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

// filterFrontmatter drops disallowed top-level keys (and their nested lines)
// from a leading `---` YAML block. Content without frontmatter is unchanged.
func filterFrontmatter(s string) string {
	nl := "\n"
	if strings.HasPrefix(s, "---\r\n") {
		nl = "\r\n"
	} else if !strings.HasPrefix(s, "---\n") {
		return s
	}
	lines := strings.Split(s, nl)
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], " \t") == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return s
	}
	out := []string{lines[0]}
	dropping := false
	for _, ln := range lines[1:end] {
		if ln == "" {
			if !dropping {
				out = append(out, ln)
			}
			continue
		}
		continuation := ln[0] == ' ' || ln[0] == '\t' || ln[0] == '-' || ln[0] == '#'
		if continuation {
			if !dropping {
				out = append(out, ln)
			}
			continue
		}
		m := fmKeyRe.FindStringSubmatch(ln)
		dropping = m == nil || !frontmatterKeys[m[1]]
		if !dropping {
			out = append(out, ln)
		}
	}
	out = append(out, lines[end:]...)
	return strings.Join(out, nl)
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
