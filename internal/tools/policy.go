// Package tools implements the zero-trust local tool runtime and permission
// gate running on the user's machine (sub / sub2agent).
package tools

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Decision is the local Policy Engine verdict for an incoming Reverse-MCP call.
type Decision string

const (
	DecisionAllow  Decision = "allow"
	DecisionPrompt Decision = "prompt"
	DecisionDeny   Decision = "deny"
)

var (
	compoundShellRe = regexp.MustCompile(`[;&|` + "`" + `<>\n]|\$\(`)
	firstWordRe     = regexp.MustCompile(`^[\w.@/-]+$`)
	subcmdWordRe    = regexp.MustCompile(`^[a-z][\w-]*$`)
)

// CommandPrefix computes the safe approval prefix for a shell command (command
// plus optional subcommand), returning "" for compound or suspicious commands
// that must never be auto-approved by prefix (adapted from cc-remote).
func CommandPrefix(command string) string {
	if compoundShellRe.MatchString(command) {
		return ""
	}
	words := strings.Fields(strings.TrimSpace(command))
	if len(words) == 0 || !firstWordRe.MatchString(words[0]) {
		return ""
	}
	if len(words) > 1 && subcmdWordRe.MatchString(words[1]) {
		return words[0] + " " + words[1]
	}
	return words[0]
}

// InsideDir reports whether target resolves inside root (preventing ../ escapes).
func InsideDir(root, target string) bool {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	absTarget := target
	if !filepath.IsAbs(absTarget) {
		absTarget = filepath.Join(absRoot, absTarget)
	}
	absTarget, err = filepath.Abs(absTarget)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// SensitivePath reports whether path touches well-known local credential stores
// that s2a denies by default regardless of remote requests.
func SensitivePath(homeDir, target string) bool {
	if homeDir == "" {
		return false
	}
	blocked := []string{
		filepath.Join(homeDir, ".ssh"),
		filepath.Join(homeDir, ".aws"),
		filepath.Join(homeDir, ".gnupg"),
		filepath.Join(homeDir, ".config", "sub2agent"),
	}
	for _, dir := range blocked {
		if InsideDir(dir, target) {
			return true
		}
	}
	return false
}

// RealPath resolves every symlink in p, including a dangling final link and
// links in a parent of a not-yet-existing file, so the gate judges where an
// operation actually lands. ok is false when the chain cannot be resolved
// (a loop, or more than 40 hops); callers must then deny.
func RealPath(p string) (string, bool) {
	return realPath(filepath.Clean(p), 0)
}

func realPath(p string, hops int) (string, bool) {
	if hops > 40 {
		return "", false
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r, true
	}
	if fi, err := os.Lstat(p); err == nil {
		if fi.Mode()&os.ModeSymlink == 0 {
			return "", false // exists but cannot be resolved (permissions)
		}
		t, err := os.Readlink(p)
		if err != nil {
			return "", false
		}
		if !filepath.IsAbs(t) {
			t = filepath.Join(filepath.Dir(p), t)
		}
		return realPath(filepath.Clean(t), hops+1)
	}
	parent := filepath.Dir(p)
	if parent == p {
		return p, true
	}
	rp, ok := realPath(parent, hops+1)
	if !ok {
		return "", false
	}
	return filepath.Join(rp, filepath.Base(p)), true
}
