package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/bayma888/sub2agent/internal/proto"
)

var (
	nonAlnumRe      = regexp.MustCompile(`[^a-zA-Z0-9]`)
	remoteToolPfxRe = regexp.MustCompile(`"mcp__remote__([A-Za-z0-9_-]+)"`)
)

// ClaudeProjectKey matches Claude Code's ~/.claude/projects/<key> encoding.
func ClaudeProjectKey(cwd string) string {
	p := cwd
	if rp, err := filepath.EvalSymlinks(cwd); err == nil {
		p = rp
	}
	name := nonAlnumRe.ReplaceAllString(p, "-")
	if len(name) <= 200 {
		return name
	}
	var hash int32
	for i := 0; i < len(p); i++ {
		hash = (hash << 5) - hash + int32(p[i])
	}
	if hash < 0 {
		hash = -hash
	}
	return fmt.Sprintf("%s-%x", name[:200], hash)
}

// TranscriptMirror writes mirrored remote session lines into the Harness's
// native local session directory so native local CLIs can resume them later.
type TranscriptMirror struct {
	Home             string
	LocalCwd         string
	ShadowCwd        string
	RewriteToolNames bool
}

// NativePath returns the native local transcript file path for an agent session.
func (m *TranscriptMirror) NativePath(agent, sessionID, subpath string) string {
	home := m.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	switch agent {
	case "claude":
		base := filepath.Join(home, ".claude", "projects", ClaudeProjectKey(m.LocalCwd))
		if subpath != "" {
			return filepath.Join(base, sessionID, filepath.FromSlash(subpath))
		}
		return filepath.Join(base, sessionID+".jsonl")
	case "codex":
		now := time.Now().UTC()
		return filepath.Join(home, ".codex", "sessions",
			now.Format("2006"), now.Format("01"), now.Format("02"),
			fmt.Sprintf("rollout-%s-%s.jsonl", now.Format("2006-01-02T15-04-05"), sessionID))
	default:
		return filepath.Join(home, ".local", "share", "sub2agent", "sessions", agent, sessionID+".jsonl")
	}
}

// Append rewrites shadow paths / optional tool prefixes and appends lines locally.
func (m *TranscriptMirror) Append(p proto.TranscriptSyncPayload) (string, error) {
	if len(p.Lines) == 0 {
		return "", nil
	}
	dst := m.NativePath(p.Agent, p.SessionID, p.Subpath)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()

	for _, line := range p.Lines {
		rewritten := line
		if m.ShadowCwd != "" && m.LocalCwd != "" {
			rewritten = strings.ReplaceAll(rewritten, m.ShadowCwd, m.LocalCwd)
		}
		if m.RewriteToolNames {
			rewritten = remoteToolPfxRe.ReplaceAllString(rewritten, `"$1"`)
		}
		if _, err := f.WriteString(rewritten + "\n"); err != nil {
			return dst, err
		}
	}
	return dst, nil
}

// LoadLocalTranscript finds a native local session file for uploading on --resume.
func LoadLocalTranscript(home, agent, localCwd, sessionID string) ([]byte, error) {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	switch agent {
	case "claude":
		own := filepath.Join(home, ".claude", "projects", ClaudeProjectKey(localCwd), sessionID+".jsonl")
		if b, err := os.ReadFile(own); err == nil {
			return b, nil
		}
		matches, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", sessionID+".jsonl"))
		if len(matches) > 0 {
			return os.ReadFile(matches[0])
		}
	case "codex":
		matches, _ := filepath.Glob(filepath.Join(home, ".codex", "sessions", "*", "*", "*", "*"+sessionID+".jsonl"))
		if len(matches) > 0 {
			return os.ReadFile(matches[0])
		}
	}
	return os.ReadFile(filepath.Join(home, ".local", "share", "sub2agent", "sessions", agent, sessionID+".jsonl"))
}
