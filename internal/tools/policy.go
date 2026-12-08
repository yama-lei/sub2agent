// Package tools implements the zero-trust local tool runtime and permission
// gate running on the user's machine (sub / sub2agent).
package tools

import (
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
