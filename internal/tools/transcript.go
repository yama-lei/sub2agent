package tools

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
)

var nonAlnumRe = regexp.MustCompile(`[^a-zA-Z0-9]`)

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
// The server sends lines already in this machine's form (its paths, tool
// names): the mirror appends them as they are, only where they continue
// the local file (dev-docs/spec.md §7).
//
// Every field of a transcript_sync frame is chosen by the server, so the
// mirror accepts only its own session's agent, validated session IDs and
// subpaths, and destinations that stay inside that agent's native session root.
type TranscriptMirror struct {
	Home     string
	LocalCwd string
	Agent    string // the only agent whose transcripts this mirror accepts
	Gzip     bool   // uploads go gzipped (the server's welcome said it takes them)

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

// ErrTranscriptDiverged is a transcript_sync that does not continue the
// local file: the session went on in two places. The file is left as it is.
var ErrTranscriptDiverged = errors.New("local transcript does not match the server's")

// Append appends the frame's lines where the local file is exactly
// p.Offset bytes long and, when p.PrefixSHA256 is set, its bytes match.
func (m *TranscriptMirror) Append(p proto.TranscriptSyncPayload) (string, error) {
	dst, err := m.NativePath(p.Agent, p.SessionID, p.Subpath)
	if err != nil {
		return "", err
	}
	if len(p.Lines) == 0 {
		return dst, nil
	}
	if p.Offset < 0 {
		return dst, fmt.Errorf("transcript offset %d", p.Offset)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return dst, err
	}
	if st.Size() != p.Offset {
		return dst, fmt.Errorf("%w: %s is %d bytes, the server continues it at %d", ErrTranscriptDiverged, dst, st.Size(), p.Offset)
	}
	if p.PrefixSHA256 != "" {
		h := sha256.New()
		if _, err := io.Copy(h, io.NewSectionReader(f, 0, p.Offset)); err != nil {
			return dst, err
		}
		if hex.EncodeToString(h.Sum(nil)) != p.PrefixSHA256 {
			return dst, fmt.Errorf("%w: %s", ErrTranscriptDiverged, dst)
		}
	}
	_, err = f.WriteAt([]byte(strings.Join(p.Lines, "\n")+"\n"), p.Offset)
	return dst, err
}

// uploadChunk bounds one transcript_upload frame before compression:
// small, so terminal input and keepalives get through between chunks on a
// slow link.
const uploadChunk = 256 << 10

// Upload sends the part of a local transcript the server asked for: from
// need.Offset to the file's last complete line, after checking the local
// file's first need.Offset bytes are the server's. When they are not, or
// there is nothing to send, it sends a skip.
func (m *TranscriptMirror) Upload(need proto.TranscriptNeed, send func(proto.TranscriptUploadPayload) error) error {
	dst, err := m.NativePath(m.Agent, need.SessionID, need.Subpath)
	if err != nil {
		return err
	}
	frame := proto.TranscriptUploadPayload{Agent: m.Agent, SessionID: need.SessionID, Subpath: need.Subpath, Offset: need.Offset}
	skip := func() error {
		frame.DataB64, frame.Final, frame.Skip = "", true, true
		return send(frame)
	}
	f, err := os.Open(dst)
	if err != nil {
		return skip()
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || need.Offset < 0 || st.Size() <= need.Offset || (need.Offset > 0 && need.PrefixSHA256 == "") {
		return skip()
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, need.Offset)); err != nil {
		return skip()
	}
	if need.Offset > 0 && hex.EncodeToString(h.Sum(nil)) != need.PrefixSHA256 {
		return skip()
	}
	end := lastLineEnd(f, need.Offset, st.Size())
	if end <= need.Offset {
		return skip()
	}
	buf := make([]byte, uploadChunk)
	for pos := need.Offset; pos < end; {
		n := int64(len(buf))
		if end-pos < n {
			n = end - pos
		}
		if _, err := f.ReadAt(buf[:n], pos); err != nil {
			return skip()
		}
		h.Write(buf[:n])
		frame.Offset, frame.DataB64 = pos, base64.StdEncoding.EncodeToString(buf[:n])
		if m.Gzip {
			var zb bytes.Buffer
			zw := gzip.NewWriter(&zb)
			_, _ = zw.Write(buf[:n])
			_ = zw.Close()
			frame.DataB64, frame.Encoding = base64.StdEncoding.EncodeToString(zb.Bytes()), "gzip"
		}
		pos += n
		if pos == end {
			frame.Final, frame.SHA256 = true, hex.EncodeToString(h.Sum(nil))
		}
		if err := send(frame); err != nil {
			return err
		}
	}
	return nil
}

// lastLineEnd is the offset just past the last "\n" in f[from:size], or
// from when there is none: a line still being written is not sent.
func lastLineEnd(f *os.File, from, size int64) int64 {
	buf := make([]byte, 64<<10)
	for end := size; end > from; {
		start := end - int64(len(buf))
		if start < from {
			start = from
		}
		b := buf[:end-start]
		if _, err := f.ReadAt(b, start); err != nil {
			return from
		}
		if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
			return start + int64(i) + 1
		}
		end = start
	}
	return from
}

// LocalTranscripts lists a project's local transcripts for
// hello.transcripts: the limit most recent sessions with their nested
// files. Only claude keeps one folder per project.
func LocalTranscripts(home, agent, cwd string, limit int) []proto.TranscriptFile {
	if agent != "claude" || home == "" {
		return nil
	}
	dir := filepath.Join(home, ".claude", "projects", ClaudeProjectKey(cwd))
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	bySession := map[string][]proto.TranscriptFile{}
	latest := map[string]int64{}
	add := func(sid, sub string, info os.FileInfo) {
		if proto.ValidSessionID(sid) != nil || (sub != "" && proto.ValidSubpath(sub) != nil) || !info.Mode().IsRegular() {
			return
		}
		m := info.ModTime().Unix()
		bySession[sid] = append(bySession[sid], proto.TranscriptFile{SessionID: sid, Subpath: sub, Size: info.Size(), MTime: m})
		if m > latest[sid] {
			latest[sid] = m
		}
	}
	for _, e := range ents {
		name := e.Name()
		if !e.IsDir() && strings.HasSuffix(name, ".jsonl") {
			if info, err := e.Info(); err == nil {
				add(strings.TrimSuffix(name, ".jsonl"), "", info)
			}
			continue
		}
		if e.IsDir() {
			subs, _ := os.ReadDir(filepath.Join(dir, name, "subagents"))
			for _, se := range subs {
				if info, err := se.Info(); err == nil && strings.HasSuffix(se.Name(), ".jsonl") {
					add(name, "subagents/"+se.Name(), info)
				}
			}
		}
	}
	sids := make([]string, 0, len(bySession))
	for sid := range bySession {
		sids = append(sids, sid)
	}
	sort.Slice(sids, func(i, j int) bool {
		if latest[sids[i]] != latest[sids[j]] {
			return latest[sids[i]] > latest[sids[j]]
		}
		return sids[i] < sids[j]
	})
	var out []proto.TranscriptFile
	for i, sid := range sids {
		if i >= limit || len(out)+len(bySession[sid]) > MaxManifestFiles {
			break
		}
		out = append(out, bySession[sid]...)
	}
	return out
}

// MaxManifestFiles is the most files a hello lists (the server's limit).
const MaxManifestFiles = 5000

// pushChunk is what one `sub sync` request carries before compression;
// pushMaxChunk is the most when a single line is longer.
const (
	pushChunk    = 4 << 20
	pushMaxChunk = 16 << 20
)

// ErrPushDiverged is a local file whose start is not the archive's copy:
// the session went on in two places, and the file is left out.
var ErrPushDiverged = errors.New("local transcript does not continue the archive's copy")

// Push sends a local transcript from need.Offset to its last complete line
// in whole-line chunks, after checking its first need.Offset bytes are the
// archive's. post appends one chunk at offset and returns the archive's
// new size; progress, when set, gets the bytes sent so far.
func (m *TranscriptMirror) Push(need proto.TranscriptNeed, post func(offset int64, data []byte) (int64, error), progress func(int64)) error {
	dst, err := m.NativePath(m.Agent, need.SessionID, need.Subpath)
	if err != nil {
		return err
	}
	f, err := os.Open(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if need.Offset < 0 || st.Size() < need.Offset {
		return ErrPushDiverged
	}
	if need.Offset > 0 {
		h := sha256.New()
		if _, err := io.Copy(h, io.NewSectionReader(f, 0, need.Offset)); err != nil {
			return err
		}
		if hex.EncodeToString(h.Sum(nil)) != need.PrefixSHA256 {
			return ErrPushDiverged
		}
	}
	end := lastLineEnd(f, need.Offset, st.Size())
	for pos := need.Offset; pos < end; {
		n := min(int64(pushChunk), end-pos)
		buf := make([]byte, n)
		if _, err := f.ReadAt(buf, pos); err != nil {
			return err
		}
		i := bytes.LastIndexByte(buf, '\n')
		if i < 0 {
			// A line longer than a chunk: send it whole, up to the limit.
			n = min(int64(pushMaxChunk), end-pos)
			buf = make([]byte, n)
			if _, err := f.ReadAt(buf, pos); err != nil {
				return err
			}
			if i = bytes.IndexByte(buf, '\n'); i < 0 {
				return fmt.Errorf("%s: a line over %d bytes", dst, pushMaxChunk)
			}
		}
		next, err := post(pos, buf[:i+1])
		if err != nil {
			return err
		}
		if next != pos+int64(i+1) {
			return fmt.Errorf("%s: the server is at %d, expected %d", dst, next, pos+int64(i+1))
		}
		pos = next
		if progress != nil {
			progress(pos - need.Offset)
		}
	}
	return nil
}

// TranscriptTitle is the first thing the user typed in a claude session
// file, cut to max runes; "" when there is none in its first lines.
func TranscriptTitle(path string, max int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, 256<<10)
	n, _ := io.ReadFull(f, buf)
	for _, line := range bytes.Split(buf[:n], []byte{'\n'}) {
		var rec struct {
			Type    string `json:"type"`
			IsMeta  bool   `json:"isMeta"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &rec) != nil || rec.Type != "user" || rec.IsMeta {
			continue
		}
		var text string
		if json.Unmarshal(rec.Message.Content, &text) != nil {
			var parts []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(rec.Message.Content, &parts) != nil {
				continue
			}
			for _, p := range parts {
				if p.Type == "text" {
					text = p.Text
					break
				}
			}
		}
		text = strings.Join(strings.Fields(text), " ")
		if text == "" || strings.HasPrefix(text, "<") {
			continue // command output and other harness-made turns
		}
		if r := []rune(text); len(r) > max {
			text = string(r[:max-1]) + "…"
		}
		return text
	}
	return ""
}
