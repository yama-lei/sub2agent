package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/yama-lei/sub2agent/internal/usage"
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
func archiveAgent(name string) bool {
	return name == "claude" || name == "codex" || name == "pi" || name == "omp"
}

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
	sid, sub      string
	arch          string // archive file; "" when this file is not archived
	encLen        int64  // length of the archive file's whole records
	local         int64  // bytes in the client's form: archived, and what the client has once synced
	sandbox       int64  // bytes of the sandbox file read so far
	mtime         int64
	dead          bool   // a line too long to sync: the file is no longer followed
	path          string // its sandbox file, once mounted
	sandboxDigest string // protect native records if the CLI rewrites the file
	localDigest   string
}

type tupload struct {
	f     *tfile
	cloud []byte // the archive's copy, which the upload continues
	got   []byte
	done  bool
	later bool // uploaded while the session runs; the cloud copy is mounted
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

	need    []proto.TranscriptNeed // uploads before launch
	later   []proto.TranscriptNeed // uploads while the session runs
	resume  string                 // the session hello.resume_id names
	upMu    sync.Mutex             // uploads arrive on whichever connection is attached
	meter   *usage.Meter           // the session's usage meter, once started
	pending map[string]*tupload
	known   map[string]*tfile // by key, until mounted
	mounts  map[string][]byte // by key: client-form bytes to place in the sandbox
	catchup []proto.TranscriptSyncPayload
	mounted bool // a transcript was placed in the sandbox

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
// still mirrored to the client, just not archived, and only the session
// being resumed is mounted, from the client's copy.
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
	if th == nil || th.Project == "" || !archiveAgent(hello.Agent) {
		return t
	}
	t.resume = hello.ResumeID
	box, userDir, status := g.archiveKey(ctx, userID, th.Key)
	if box == nil {
		t.status = status
		if th.ResumeLocal {
			t.planLocal(th.Files)
		}
		return t
	}
	t.status, t.box, t.project = proto.TranscriptsOn, box, th.Project
	t.dir = filepath.Join(userDir, hello.Agent, th.Project)
	limit := g.cfg.Transcript.MountRecent
	if limit <= 0 {
		limit = 50
	}
	t.plan(th.Files, hello.ResumeID, limit)
	return t
}

// planLocal asks for the resumed session's own files when there is no
// archive: they go into this sandbox and nowhere else.
func (t *transcripts) planLocal(files []proto.TranscriptFile) {
	for _, f := range files {
		key := tkey(f.SessionID, f.Subpath)
		if f.SessionID != t.resume || f.Size == 0 || f.Size > maxTranscriptBytes || t.known[key] != nil {
			continue
		}
		file := &tfile{sid: f.SessionID, sub: f.Subpath, mtime: f.MTime}
		t.known[key] = file
		t.need = append(t.need, proto.TranscriptNeed{SessionID: f.SessionID, Subpath: f.Subpath})
		t.pending[key] = &tupload{f: file}
	}
}

// history reports whether the harness can find earlier sessions here.
func (t *transcripts) history() bool {
	return t != nil && (t.box != nil || t.mounted)
}

// archiveKey opens a user's archive with the key `sub login` saved. It
// returns the box and the archive's directory for the current generation,
// or nil and the status to report (off, or key_stale).
func (g *Gateway) archiveKey(ctx context.Context, userID, keyB64 string) (*crypto.Box, string, string) {
	keys, ok := g.cp.(TranscriptKeys)
	if !ok || keyB64 == "" || g.cfg.DataDir == "" || !storageIDRe.MatchString(userID) {
		return nil, "", proto.TranscriptsOff
	}
	kek, err := base64.StdEncoding.DecodeString(keyB64)
	if err != nil || len(kek) != crypto.KeySize {
		return nil, "", proto.TranscriptsKeyStale
	}
	dek, gen, err := keys.TranscriptDEK(ctx, userID, kek)
	if errors.Is(err, controlplane.ErrTranscriptKeyStale) {
		return nil, "", proto.TranscriptsKeyStale
	}
	if err != nil {
		log.Printf("transcripts: user %s: archive key: %v", userID, err)
		return nil, "", proto.TranscriptsOff
	}
	box, err := crypto.NewBox(dek)
	if err != nil {
		log.Printf("transcripts: user %s: archive key: %v", userID, err)
		return nil, "", proto.TranscriptsOff
	}
	userDir := filepath.Join(g.cfg.DataDir, "transcripts", userID)
	dropOtherGenerations(userDir, gen)
	return box, filepath.Join(userDir, strconv.Itoa(gen)), proto.TranscriptsOn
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

	// The archive holds the sessions sub2agent has run; a session only on
	// this machine is uploaded only to be resumed (else `sub sync`).
	for k, e := range entries {
		if !e.inArchive && e.sid != resumeID {
			delete(entries, k)
		}
	}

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
		if e.inArchive && e.sid != t.resume {
			// Not needed to start: mount what the archive has, take the
			// rest in the background.
			t.mounts[key] = cloud
			t.later = append(t.later, n)
			t.pending[key] = &tupload{f: f, cloud: cloud, later: true}
			return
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
	return &proto.TranscriptWelcome{Status: t.status, Need: t.need, Later: t.later, Gzip: t.status == proto.TranscriptsOn || len(t.need) > 0}
}

// pendingLeft counts the uploads the launch waits for.
func (t *transcripts) pendingLeft() int {
	n := 0
	for _, u := range t.pending {
		if !u.done && !u.later {
			n++
		}
	}
	return n
}

// upload takes one transcript_upload frame. An error is a frame the
// server did not ask for: before launch it ends the session, while the
// session runs it drops that upload.
func (t *transcripts) upload(tu *proto.TranscriptUploadPayload) error {
	t.upMu.Lock()
	defer t.upMu.Unlock()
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
	data, err := decodeUpload(tu, maxTranscriptBytes-int64(len(u.cloud)+len(u.got)))
	if err != nil {
		u.done = true
		return fmt.Errorf("transcript upload %s: %w", key, err)
	}
	have := int64(len(u.cloud) + len(u.got))
	if tu.Offset != have {
		u.done = true
		return fmt.Errorf("transcript upload %s at offset %d, want %d", key, tu.Offset, have)
	}
	u.got = append(u.got, data...)
	if !tu.Final {
		return nil
	}
	u.done = true
	cloudLen := int64(len(u.cloud))
	full := append(u.cloud, u.got...)
	u.cloud, u.got = nil, nil
	if hexSHA(full) != tu.SHA256 {
		log.Printf("transcripts: %s: upload does not match its checksum; not archived", t.aadName(tu.SessionID, tu.Subpath))
		return nil
	}
	if u.later {
		t.finishLater(key, u.f, cloudLen, full)
		return nil
	}
	f := u.f
	added := full[f.local:]
	if len(added) > 0 && f.arch != "" {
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

// finishLater archives a background upload and, when the harness has not
// touched the file since it was mounted, appends the new lines to it so a
// later /resume sees them. A file the harness wrote to meanwhile went on
// here too: the upload is dropped, as a diverged file would be.
func (t *transcripts) finishLater(key string, f *tfile, cloudLen int64, full []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	added := full[cloudLen:]
	if f.arch == "" || f.local != cloudLen || len(added) == 0 {
		return
	}
	if f.path == "" {
		// Arrived before the mount: archive it and mount it whole.
		if _, ok := t.mounts[key]; !ok {
			return
		}
		encLen, err := appendArchive(t.box, f.arch, t.aadName(f.sid, f.sub), f.encLen, f.local, added)
		if err != nil {
			log.Printf("transcripts: %s: %v", t.aadName(f.sid, f.sub), err)
			f.arch = ""
			return
		}
		f.encLen, f.local = encLen, int64(len(full))
		t.mounts[key] = full
		return
	}
	if st, err := os.Stat(f.path); err != nil || st.Size() != f.sandbox {
		return
	}
	encLen, err := appendArchive(t.box, f.arch, t.aadName(f.sid, f.sub), f.encLen, f.local, added)
	if err != nil {
		log.Printf("transcripts: %s: %v", t.aadName(f.sid, f.sub), err)
		f.arch = ""
		return
	}
	f.encLen, f.local = encLen, int64(len(full))
	sb := []byte(t.toSandbox.apply(string(added)))
	write := func() ([]byte, error) {
		fh, err := os.OpenFile(f.path, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, err
		}
		defer fh.Close()
		if _, err := fh.Write(sb); err != nil {
			return nil, err
		}
		f.sandbox += int64(len(sb))
		if t.agent != "claude" {
			f.sandboxDigest = hexSHA([]byte(t.toSandbox.apply(string(full))))
			f.localDigest = hexSHA(full)
		}
		return sb, nil
	}
	// The added turns ran on the user's machine: never this session's usage.
	if t.meter != nil {
		t.meter.Exclude(f.path, write)
		return
	}
	_, _ = write()
}

// maxUploadChunk bounds one decoded transcript_upload frame.
const maxUploadChunk = 16 << 20

// decodeUpload returns a frame's data, gunzipped when it says so, and
// refuses more than limit bytes (or maxUploadChunk).
func decodeUpload(tu *proto.TranscriptUploadPayload, limit int64) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(tu.DataB64)
	if err != nil {
		return nil, err
	}
	if limit > maxUploadChunk {
		limit = maxUploadChunk
	}
	switch tu.Encoding {
	case "":
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		raw, err = io.ReadAll(io.LimitReader(zr, limit+1))
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("encoding %q", tu.Encoding)
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("chunk over %d bytes", limit)
	}
	return raw, nil
}

// mount writes the transcripts to place in the sandbox, in the sandbox's
// form, into the harness's session directory projDir.
func (t *transcripts) mount(projDir string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, data := range t.mounts {
		f := t.known[key]
		dst := filepath.Join(projDir, f.sid+".jsonl")
		if t.agent != "" && t.agent != "claude" {
			if !isUUID(f.sid) || f.sub != "" {
				continue
			}
			header, rest, _ := bytes.Cut(data, []byte{'\n'})
			var h struct {
				Type, ID, Timestamp string
				Payload             struct{ ID string }
			}
			if json.Unmarshal(header, &h) != nil {
				continue
			}
			if t.agent == "omp" && h.Type == "title" {
				header, _, _ = bytes.Cut(rest, []byte{'\n'})
				if json.Unmarshal(header, &h) != nil {
					continue
				}
			}
			stamp, err := time.Parse(time.RFC3339Nano, h.Timestamp)
			if err != nil {
				continue
			}
			if t.agent == "codex" {
				if h.Type != "session_meta" || h.Payload.ID != f.sid {
					continue
				}
				dst = filepath.Join(projDir, stamp.Format("2006/01/02"), "rollout-"+stamp.Format("2006-01-02T15-04-05")+"-"+f.sid+".jsonl")
			} else {
				if h.Type != "session" || h.ID != f.sid {
					continue
				}
				dst = filepath.Join(projDir, strings.Replace(stamp.UTC().Format("2006-01-02T15-04-05.000Z"), ".", "-", 1)+"_"+f.sid+".jsonl")
			}
		}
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
		if t.agent != "claude" {
			f.sandboxDigest = hexSHA(sb)
			f.localDigest = hexSHA(data)
		}
		f.sandbox = int64(len(sb))
		f.path = dst
		t.files[dst] = f
		t.mounted = true
	}
	for key, u := range t.pending {
		if !u.later {
			delete(t.pending, key)
		}
	}
	t.mounts, t.known = nil, nil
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
	case "pi", "omp":
		files, _ := filepath.Glob(filepath.Join(s.accountHome, "."+s.agent, "agent", "sessions", "*", "*.jsonl"))
		for _, p := range files {
			stem := strings.TrimSuffix(filepath.Base(p), ".jsonl")
			if len(stem) > 36 && isUUID(stem[len(stem)-36:]) {
				out[p] = [2]string{stem[len(stem)-36:], ""}
			}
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
		if t.agent != "claude" {
			// A rewritten JSONL is no longer an append. Never join its
			// suffix to a different history (including same-length rewrites).
			digest, err := continuedDigest(path, f.sandbox, f.sandboxDigest, lines)
			if err != nil {
				f.dead = true
				log.Printf("session %s: history changed before offset, keeping archived copy of %s", s.id, f.sid)
				continue
			}
			f.sandboxDigest = digest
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
			Agent:        s.agent,
			SessionID:    f.sid,
			Subpath:      f.sub,
			Offset:       f.local,
			PrefixSHA256: f.localDigest,
			Lines:        splitLines([]byte(local)),
		})
		f.localDigest = ""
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

// Keep the memory cost of checking a rewritten native record bounded.
func continuedDigest(path string, offset int64, expected string, lines []byte) (string, error) {
	h := sha256.New()
	if offset > 0 {
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if _, err = io.CopyN(h, f, offset); err != nil {
			return "", err
		}
		if hex.EncodeToString(h.Sum(nil)) != expected {
			return "", errors.New("native transcript changed")
		}
	}
	h.Write(lines)
	return hex.EncodeToString(h.Sum(nil)), nil
}
