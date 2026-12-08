package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

const (
	// MaxMCPToolNameLen matches Claude Code's 64-char limit minus the
	// "mcp__remote__" (13 chars) prefix = 51 chars (adapted from yetone/magpie).
	MaxMCPToolNameLen = 51
)

// SanitizeToolName maps an arbitrary client/MCP tool name into a deterministic
// Claude-Code-safe identifier containing only [A-Za-z0-9_-] within
// MaxMCPToolNameLen characters. Distinct raw names (e.g. "a.b" vs "a_b")
// remain collision-free via a deterministic 12-hex-char SHA-256 suffix.
func SanitizeToolName(raw string) string {
	clean, changed := sanitizeChars(raw)
	if !changed && len(clean) <= MaxMCPToolNameLen && !hasHashSuffix(clean) && clean != "" {
		return clean
	}
	sum := sha256.Sum256([]byte(raw))
	suffix := "_" + hex.EncodeToString(sum[:6]) // 13 chars: "_" + 12 hex
	prefix := clean
	if prefix == "" {
		prefix = "tool"
	}
	maxPrefix := MaxMCPToolNameLen - len(suffix)
	if len(prefix) > maxPrefix {
		prefix = prefix[:maxPrefix]
	}
	return prefix + suffix
}

func sanitizeChars(s string) (string, bool) {
	var b strings.Builder
	b.Grow(len(s))
	changed := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
			changed = true
		}
	}
	return b.String(), changed
}

func hasHashSuffix(s string) bool {
	if len(s) < 13 || s[len(s)-13] != '_' {
		return false
	}
	for i := len(s) - 12; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
