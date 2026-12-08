package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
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

// TranscriptMirror writes mirrored remote session lines into the harness's
// native local session directory so native local CLIs can resume them later.
//
// Every field of a transcript_sync frame is chosen by the server, so the
// mirror accepts only its own session's agent, validated session IDs and
// subpaths, and destinations that stay inside that agent's native session root.
type TranscriptMirror struct {
	Home             string
	LocalCwd         string
	ShadowCwd        string
	LocalHome        string // client home; rewritten from ShadowHome when views differ
	ShadowHome       string
	Agent            string // the only agent whose transcripts this mirror accepts
	RewriteToolNames bool

	mu     sync.Mutex
	codex  map[string]string // session id -> local rollout file
	nowFor func() time.Time  // tests
}

func (m *TranscriptMirror) home() string {
	if m.Home != "" {
		return m.Home
	}
	h, _ := os.UserHomeDir()
	return h
}

// NativePath returns the local transcript file for an agent session, or for a
// file nested under it (subpath, e.g. "subagents/agent-1.jsonl").
func (m *TranscriptMirror) NativePath(agent, sessionID, subpath string) (string, error) {
	if m.Agent == "" || agent != m.Agent {
		return "", fmt.Errorf("transcript for agent %q does not belong to this %q session", agent, m.Agent)
	}
	if err := proto.ValidSessionID(sessionID); err != nil {
		return "", err
	}
	if subpath != "" {
		if err := proto.ValidSubpath(subpath); err != nil {
			return "", err
		}
	}
	home := m.home()
	if home == "" {
		return "", fmt.Errorf("no home directory for transcript mirror")
	}
	var root, dst string
	switch agent {
	case "claude":
		root = filepath.Join(home, ".claude", "projects", ClaudeProjectKey(m.LocalCwd))
	case "codex":
		if subpath != "" {
			return "", fmt.Errorf("codex transcripts have no nested files (got %q)", subpath)
		}
		root = filepath.Join(home, ".codex", "sessions")
		dst = m.codexRollout(root, sessionID)
	default:
		root = filepath.Join(home, ".local", "share", "sub2agent", "sessions", agent)
	}
	if dst == "" {
		if subpath != "" {
			dst = filepath.Join(root, sessionID, filepath.FromSlash(subpath))
		} else {
			dst = filepath.Join(root, sessionID+".jsonl")
		}
	}
	if dst == root || !InsideDir(root, dst) {
		return "", fmt.Errorf("transcript path %s escapes %s", dst, root)
	}
	return dst, nil
}

// codexRollout picks one local rollout file per session: the existing one when
// the session was resumed from this machine, else a new name fixed at first use.
func (m *TranscriptMirror) codexRollout(root, sessionID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.codex[sessionID]; ok {
		return p
	}
	// sessionID is validated: no glob metacharacters.
	matches, _ := filepath.Glob(filepath.Join(root, "*", "*", "*", "rollout-*-"+sessionID+".jsonl"))
	var p string
	if len(matches) > 0 {
		sort.Strings(matches)
		p = matches[len(matches)-1]
	} else {
		now := time.Now()
		if m.nowFor != nil {
			now = m.nowFor()
		}
		// codex names rollouts in local time.
		p = filepath.Join(root, now.Format("2006"), now.Format("01"), now.Format("02"),
			fmt.Sprintf("rollout-%s-%s.jsonl", now.Format("2006-01-02T15-04-05"), sessionID))
	}
	if m.codex == nil {
		m.codex = map[string]string{}
	}
	m.codex[sessionID] = p
	return p
}

// Append rewrites shadow paths / optional tool prefixes and appends lines locally.
func (m *TranscriptMirror) Append(p proto.TranscriptSyncPayload) (string, error) {
	dst, err := m.NativePath(p.Agent, p.SessionID, p.Subpath)
	if err != nil {
		return "", err
	}
	if len(p.Lines) == 0 {
		return dst, nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()

	// Longest prefix first so a shadow home nested in the shadow cwd (or the
	// reverse) is rewritten to the right local path.
	type pair struct{ from, to string }
	var rewrites []pair
	if m.ShadowCwd != "" && m.LocalCwd != "" && m.ShadowCwd != m.LocalCwd {
		rewrites = append(rewrites, pair{m.ShadowCwd, m.LocalCwd})
	}
	if m.ShadowHome != "" && m.LocalHome != "" && m.ShadowHome != m.LocalHome {
		rewrites = append(rewrites, pair{m.ShadowHome, m.LocalHome})
	}
	sort.Slice(rewrites, func(i, j int) bool { return len(rewrites[i].from) > len(rewrites[j].from) })

	for _, line := range p.Lines {
		rewritten := line
		for _, rw := range rewrites {
			rewritten = strings.ReplaceAll(rewritten, rw.from, rw.to)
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
	if err := proto.ValidAgentName(agent); err != nil {
		return nil, err
	}
	if err := proto.ValidSessionID(sessionID); err != nil {
		return nil, err
	}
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
