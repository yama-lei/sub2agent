package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/password"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// Transcript cloud sync (dev-docs/spec.md §7): the server keeps each
// user's transcripts encrypted under a key only the user's password
// opens, places a project's recent ones where the harness looks for them,
// and streams what the harness writes back in the client's form.

// TranscriptKeys is a control plane that keeps users' transcript archive
// keys; controlplane's SQLiteProvider is one.
type TranscriptKeys interface {
	TranscriptDEK(ctx context.Context, userID string, kek []byte) ([]byte, int, error)
}

// TranscriptKeyIssuer is a control plane that can derive a user's
// transcript key from their portal password.
type TranscriptKeyIssuer interface {
	PasswordHash(ctx context.Context, userID string) (string, error)
	TranscriptKEK(ctx context.Context, userID, pw string) ([]byte, error)
}

const (
	maxManifestFiles = 5000
	// tailChunk is what one tail pass reads of a file; a line longer than
	// it is read whole, up to maxTranscriptLine.
	tailChunk         = 8 << 20
	maxTranscriptLine = 64 << 20
	// catchupChunk bounds the lines of one catch-up transcript_sync.
	catchupChunk = 4 << 20
)

var (
	remoteToolNameRe = regexp.MustCompile(`"mcp__remote__([A-Za-z0-9_-]+)"`)
	storageIDRe      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

// validTranscriptHello checks hello.transcripts. Its project key and
// session ids become archive paths.
func validTranscriptHello(t *proto.TranscriptHello) error {
	if t == nil {
		return nil
	}
	if len(t.Key) > 128 {
		return fmt.Errorf("key too long")
	}
	if t.Project != "" && !projectKeyRe.MatchString(t.Project) {
		return fmt.Errorf("project %q is not a project key", t.Project)
	}
	if t.Home != "" {
		if err := proto.ValidClientPath(t.Home); err != nil {
			return fmt.Errorf("home: %w", err)
		}
	}
	if len(t.Files) > maxManifestFiles {
		return fmt.Errorf("%d files, at most %d", len(t.Files), maxManifestFiles)
	}
	for _, f := range t.Files {
		if err := proto.ValidSessionID(f.SessionID); err != nil {
			return err
		}
		if f.Subpath != "" {
			if err := proto.ValidSubpath(f.Subpath); err != nil {
				return err
			}
		}
		if f.Size < 0 {
			return fmt.Errorf("file %s: negative size", f.SessionID)
		}
	}
	return nil
}

// tfile is one transcript of a session.
type tfile struct {
	sid, sub string
	arch     string // archive file; "" when this file is not archived
	encLen   int64  // length of the archive file's whole records
	local    int64  // bytes in the client's form: archived, and what the client has once synced
	sandbox  int64  // bytes of the sandbox file read so far
	mtime    int64
	dead     bool // a line too long to sync: the file is no longer followed
}

type tupload struct {
	f     *tfile
	cloud []byte // the archive's copy, which the upload continues
	got   []byte
	done  bool
}

// transcripts is a session's transcript sync.
type transcripts struct {
	agent     string
	status    string
	box       *crypto.Box // nil: no archive
	dir       string      // the project's archive directory
	project   string
	toLocal   pathMap
	toSandbox pathMap
	strip     bool // remote tool names lose their mcp__remote__ prefix

	need    []proto.TranscriptNeed
	pending map[string]*tupload
	known   map[string]*tfile // by key, until mounted
	mounts  map[string][]byte // by key: client-form bytes to place in the sandbox
	catchup []proto.TranscriptSyncPayload

	mu    sync.Mutex        // one tail pass at a time
	files map[string]*tfile // by sandbox path
}

func tkey(sid, sub string) string {
	if sub == "" {
		return sid
	}
	return sid + "/" + sub
}

func (t *transcripts) archPath(sid, sub string) string {
	if sub == "" {
		return filepath.Join(t.dir, sid+".jsonl.enc")
	}
	return filepath.Join(t.dir, sid, filepath.FromSlash(sub)+".enc")
}

// aadName names a transcript in its records' AAD.
func (t *transcripts) aadName(sid, sub string) string {
	return t.agent + "/" + t.project + "/" + tkey(sid, sub)
}

func hexSHA(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// openTranscripts sets up hello's transcript sync. Sync off (no key, a
// stale key, no archive) never fails the session: its transcripts are
// still mirrored to the client, just not archived or mounted.
func (g *Gateway) openTranscripts(ctx context.Context, userID string, hello *proto.HelloPayload, shadowDir, accountHome string) *transcripts {
	t := &transcripts{
		agent:   hello.Agent,
		status:  proto.TranscriptsOff,
		pending: map[string]*tupload{},
		known:   map[string]*tfile{},
		mounts:  map[string][]byte{},
		files:   map[string]*tfile{},
	}
	th := hello.Transcripts
	var localHome string
	if th != nil {
		localHome, t.strip = th.Home, th.RewriteToolNames
	}
	t.toLocal = newPathMap([2]string{shadowDir, hello.Cwd}, [2]string{accountHome, localHome})
	t.toSandbox = newPathMap([2]string{hello.Cwd, shadowDir}, [2]string{localHome, accountHome})
	if th == nil || th.Key == "" || th.Project == "" || hello.Agent != "claude" || g.cfg.DataDir == "" || !storageIDRe.MatchString(userID) {
		return t
	}
	keys, ok := g.cp.(TranscriptKeys)
	if !ok {
		return t
	}
	kek, err := base64.StdEncoding.DecodeString(th.Key)
	if err != nil || len(kek) != crypto.KeySize {
		t.status = proto.TranscriptsKeyStale
		return t
	}
	dek, gen, err := keys.TranscriptDEK(ctx, userID, kek)
	if errors.Is(err, controlplane.ErrTranscriptKeyStale) {
		t.status = proto.TranscriptsKeyStale
		return t
	}
	if err != nil {
		log.Printf("transcripts: user %s: archive key: %v", userID, err)
		return t
	}
	box, err := crypto.NewBox(dek)
	if err != nil {
		log.Printf("transcripts: user %s: archive key: %v", userID, err)
		return t
	}
	userDir := filepath.Join(g.cfg.DataDir, "transcripts", userID)
	dropOtherGenerations(userDir, gen)
	t.status, t.box, t.project = proto.TranscriptsOn, box, th.Project
	t.dir = filepath.Join(userDir, strconv.Itoa(gen), hello.Agent, th.Project)
	limit := g.cfg.Transcript.MountRecent
	if limit <= 0 {
		limit = 50
	}
	t.plan(th.Files, hello.ResumeID, limit)
	return t
}

// dropOtherGenerations deletes archives a key reset made unreadable.
func dropOtherGenerations(userDir string, gen int) {
	ents, err := os.ReadDir(userDir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if e.Name() != strconv.Itoa(gen) {
			_ = os.RemoveAll(filepath.Join(userDir, e.Name()))
		}
	}
}

type tentry struct {
	sid, sub  string
	local     int64 // -1: not on the client
	inArchive bool
	mtime     int64
}

// plan compares the client's files with the archive's, for the limit
// most recent sessions and the one being resumed (§7.4).
func (t *transcripts) plan(files []proto.TranscriptFile, resumeID string, limit int) {
	entries := map[string]*tentry{}
	for _, f := range files {
		entries[tkey(f.SessionID, f.Subpath)] = &tentry{sid: f.SessionID, sub: f.Subpath, local: f.Size, mtime: f.MTime}
	}
	_ = filepath.WalkDir(t.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".enc") {
			return nil
		}
		rel, err := filepath.Rel(t.dir, p)
		if err != nil {
			return nil
		}
		rel = strings.TrimSuffix(filepath.ToSlash(rel), ".enc")
		var sid, sub string
		if i := strings.IndexByte(rel, '/'); i >= 0 {
			sid, sub = rel[:i], rel[i+1:]
			if proto.ValidSubpath(sub) != nil {
				return nil
			}
		} else if strings.HasSuffix(rel, ".jsonl") {
			sid = strings.TrimSuffix(rel, ".jsonl")
		}
		if proto.ValidSessionID(sid) != nil {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		e := entries[tkey(sid, sub)]
		if e == nil {
			e = &tentry{sid: sid, sub: sub, local: -1}
			entries[tkey(sid, sub)] = e
		}
		e.inArchive = true
		if m := info.ModTime().Unix(); m > e.mtime {
			e.mtime = m
		}
		return nil
	})

	// Most recent sessions first; a session's files go together.
	recent := map[string]int64{}
	for _, e := range entries {
		if e.mtime > recent[e.sid] || recent[e.sid] == 0 {
			recent[e.sid] = e.mtime
		}
	}
	sids := make([]string, 0, len(recent))
	for sid := range recent {
		sids = append(sids, sid)
	}
	sort.Slice(sids, func(i, j int) bool {
		if recent[sids[i]] != recent[sids[j]] {
			return recent[sids[i]] > recent[sids[j]]
		}
		return sids[i] < sids[j]
	})
	keep := map[string]bool{}
	for i, sid := range sids {
		if i < limit || sid == resumeID {
			keep[sid] = true
		}
	}
	keys := make([]string, 0, len(entries))
	for k, e := range entries {
		if keep[e.sid] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		t.planFile(entries[k])
	}
}

func (t *transcripts) planFile(e *tentry) {
	key := tkey(e.sid, e.sub)
	f := &tfile{sid: e.sid, sub: e.sub, arch: t.archPath(e.sid, e.sub), mtime: e.mtime}
	var cloud []byte
	if e.inArchive {
		plain, encLen, err := readArchive(t.box, f.arch, t.aadName(e.sid, e.sub))
		if err != nil {
			// Neither mounted nor appended to: the file stays as it is.
			log.Printf("transcripts: %s: %v", t.aadName(e.sid, e.sub), err)
			return
		}
		cloud, f.encLen, f.local = plain, encLen, int64(len(plain))
	}
	t.known[key] = f
	cl := int64(len(cloud))
	switch {
	case e.local == cl:
		t.mounts[key] = cloud
	case e.local > cl && e.local <= maxTranscriptBytes:
		n := proto.TranscriptNeed{SessionID: e.sid, Subpath: e.sub, Offset: cl}
		if cl > 0 {
			n.PrefixSHA256 = hexSHA(cloud)
		}
		t.need = append(t.need, n)
		t.pending[key] = &tupload{f: f, cloud: cloud}
	case e.local > cl:
		if e.inArchive {
			t.mounts[key] = cloud
		}
	default: // the archive's copy is longer: the client catches up after launch
		t.mounts[key] = cloud
		from := e.local
		if from < 0 {
			from = 0
		}
		t.queueCatchup(f, cloud, from)
	}
}

// queueCatchup sends the client cloud[from:], in frames of whole lines.
func (t *transcripts) queueCatchup(f *tfile, cloud []byte, from int64) {
	data := cloud[from:]
	if len(data) == 0 || data[len(data)-1] != '\n' {
		return
	}
	off := from
	for len(data) > 0 {
		n := len(data)
		if n > catchupChunk {
			n = catchupChunk
			if i := strings.LastIndexByte(string(data[:n]), '\n'); i >= 0 {
				n = i + 1
			} else {
				n += strings.IndexByte(string(data[n:]), '\n') + 1
			}
		}
		p := proto.TranscriptSyncPayload{Agent: t.agent, SessionID: f.sid, Subpath: f.sub, Offset: off, Lines: splitLines(data[:n])}
		if off == from && from > 0 {
			p.PrefixSHA256 = hexSHA(cloud[:from])
		}
		t.catchup = append(t.catchup, p)
		off += int64(n)
		data = data[n:]
	}
}

// welcome is the welcome's answer to hello.transcripts.
func (t *transcripts) welcome() *proto.TranscriptWelcome {
	return &proto.TranscriptWelcome{Status: t.status, Need: t.need}
}

func (t *transcripts) pendingLeft() int {
	n := 0
	for _, u := range t.pending {
		if !u.done {
			n++
		}
	}
	return n
}

// upload takes one transcript_upload frame. An error is a frame the
// server did not ask for, which ends the session before it starts.
func (t *transcripts) upload(tu *proto.TranscriptUploadPayload) error {
	if tu.Agent != t.agent {
		return fmt.Errorf("transcript upload for agent %q in a %q session", tu.Agent, t.agent)
	}
	key := tkey(tu.SessionID, tu.Subpath)
	u := t.pending[key]
	if u == nil || u.done {
		return fmt.Errorf("transcript upload for %s was not asked for", key)
	}
	if tu.Skip {
		// The client's file does not continue the archive's: leave both.
		u.done = true
		return nil
	}
	data, err := base64.StdEncoding.DecodeString(tu.DataB64)
	if err != nil {
		return fmt.Errorf("transcript upload %s: %w", key, err)
	}
	have := int64(len(u.cloud) + len(u.got))
	if tu.Offset != have {
		return fmt.Errorf("transcript upload %s at offset %d, want %d", key, tu.Offset, have)
	}
	if have+int64(len(data)) > maxTranscriptBytes {
		return fmt.Errorf("transcript upload %s exceeds %d bytes", key, maxTranscriptBytes)
	}
	u.got = append(u.got, data...)
	if !tu.Final {
		return nil
	}
	u.done = true
	full := append(u.cloud, u.got...)
	u.cloud, u.got = nil, nil
	if hexSHA(full) != tu.SHA256 {
		log.Printf("transcripts: %s: upload does not match its checksum; not archived", t.aadName(tu.SessionID, tu.Subpath))
		return nil
	}
	f := u.f
	added := full[f.local:]
	if len(added) > 0 {
		encLen, err := appendArchive(t.box, f.arch, t.aadName(f.sid, f.sub), f.encLen, f.local, added)
		if err != nil {
			log.Printf("transcripts: %s: %v", t.aadName(f.sid, f.sub), err)
			f.arch = ""
		}
		f.encLen = encLen
	}
	f.local = int64(len(full))
	f.mtime = time.Now().Unix()
	t.mounts[key] = full
	return nil
}

// mount writes the transcripts to place in the sandbox, in the sandbox's
// form, into the harness's session directory projDir.
func (t *transcripts) mount(projDir string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, data := range t.mounts {
		f := t.known[key]
		dst := filepath.Join(projDir, f.sid+".jsonl")
		if f.sub != "" {
			dst = filepath.Join(projDir, f.sid, filepath.FromSlash(f.sub))
		}
		if !strings.HasPrefix(dst, projDir+string(filepath.Separator)) {
			return fmt.Errorf("transcript %s escapes %s", key, projDir)
		}
		sb := []byte(t.toSandbox.apply(string(data)))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(dst, sb, 0o600); err != nil {
			return err
		}
		if f.mtime > 0 {
			m := time.Unix(f.mtime, 0)
			_ = os.Chtimes(dst, m, m)
		}
		f.sandbox = int64(len(sb))
		t.files[dst] = f
	}
	t.mounts, t.known, t.pending = nil, nil, nil
	return nil
}

// newFile follows a transcript the harness started in this session.
func (t *transcripts) newFile(sid, sub string) *tfile {
	f := &tfile{sid: sid, sub: sub}
	if t.box != nil {
		f.arch = t.archPath(sid, sub)
		if _, err := os.Stat(f.arch); err == nil {
			// Archived but not mounted: appending from 0 would break it.
			f.arch = ""
		}
	}
	return f
}

// transcriptFiles lists the harness's transcripts in the sandbox, with
// each one's session id and subpath.
func (s *Session) transcriptFiles() map[string][2]string {
	out := map[string][2]string{}
	switch s.agent {
	case "claude":
		projects := filepath.Join(s.accountHome, ".claude", "projects")
		main, _ := filepath.Glob(filepath.Join(projects, "*", "*.jsonl"))
		for _, p := range main {
			out[p] = [2]string{strings.TrimSuffix(filepath.Base(p), ".jsonl"), ""}
		}
		subs, _ := filepath.Glob(filepath.Join(projects, "*", "*", "subagents", "*.jsonl"))
		for _, p := range subs {
			out[p] = [2]string{filepath.Base(filepath.Dir(filepath.Dir(p))), "subagents/" + filepath.Base(p)}
		}
	case "codex":
		rollouts, _ := filepath.Glob(filepath.Join(s.accountHome, ".codex", "sessions", "*", "*", "*", "*.jsonl"))
		for _, p := range rollouts {
			out[p] = [2]string{codexRolloutSessionID(p), ""}
		}
	}
	for p, id := range out {
		if proto.ValidSessionID(id[0]) != nil || (id[1] != "" && proto.ValidSubpath(id[1]) != nil) {
			delete(out, p)
		}
	}
	return out
}

// tailPass sends (and archives) what the harness appended to its
// transcripts since the last pass: whole lines only, in the client's form.
// The first pass sends the catch-up of files the archive had more of.
func (s *Session) tailPass() {
	t := s.ts
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, p := range t.catchup {
		s.sendControl(proto.FrameTranscriptSync, "", p)
	}
	t.catchup = nil
	paths := s.transcriptFiles()
	names := make([]string, 0, len(paths))
	for p := range paths {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, path := range names {
		f := t.files[path]
		if f == nil {
			f = t.newFile(paths[path][0], paths[path][1])
			t.files[path] = f
		}
		if f.dead {
			continue
		}
		data, err := readFrom(path, f.sandbox, tailChunk)
		if err != nil {
			continue
		}
		lines := completeLines(data)
		if lines == nil && len(data) == tailChunk {
			data, _ = readFrom(path, f.sandbox, maxTranscriptLine)
			if lines = completeLines(data); lines == nil && len(data) == maxTranscriptLine {
				log.Printf("session %s: transcript %s has a line over %d bytes; no longer synced", s.id, tkey(f.sid, f.sub), maxTranscriptLine)
				f.dead = true
				continue
			}
		}
		if len(lines) == 0 {
			continue
		}
		f.sandbox += int64(len(lines))
		local := validUTF8(t.toLocal.apply(string(lines)))
		if t.strip {
			local = remoteToolNameRe.ReplaceAllString(local, `"$1"`)
		}
		if f.arch != "" {
			encLen, err := appendArchive(t.box, f.arch, t.aadName(f.sid, f.sub), f.encLen, f.local, []byte(local))
			if err != nil {
				log.Printf("session %s: archiving %s: %v", s.id, tkey(f.sid, f.sub), err)
				f.arch = ""
			}
			f.encLen = encLen
		}
		s.sendControl(proto.FrameTranscriptSync, "", proto.TranscriptSyncPayload{
			Agent:     s.agent,
			SessionID: f.sid,
			Subpath:   f.sub,
			Offset:    f.local,
			Lines:     splitLines([]byte(local)),
		})
		f.local += int64(len(local))
	}
}

// handleTranscriptKey is POST /v1/transcript-key, what `sub login` calls:
// given the user's portal password, it returns their transcript key.
func (g *Gateway) handleTranscriptKey(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	principal, err := g.cp.Authenticate(r.Context(), token)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	iss, ok := g.cp.(TranscriptKeyIssuer)
	if !ok || g.cfg.DataDir == "" {
		http.Error(w, "this server keeps no transcripts", http.StatusNotFound)
		return
	}
	var in struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil || in.Password == "" {
		http.Error(w, "want {\"password\": ...}", http.StatusBadRequest)
		return
	}
	hash, err := iss.PasswordHash(r.Context(), principal.UserID)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if hash == "" {
		password.Waste(in.Password)
		http.Error(w, "this user has no portal password yet: ask an admin for one", http.StatusForbidden)
		return
	}
	if password.Verify(in.Password, hash) != nil {
		http.Error(w, "wrong password", http.StatusForbidden)
		return
	}
	kek, err := iss.TranscriptKEK(r.Context(), principal.UserID, in.Password)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]string{"key": base64.StdEncoding.EncodeToString(kek)})
}
