package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// `sub sync` (dev-docs/spec.md §7.6): a session uploads only what it
// needs, so a project's older local history reaches the archive here, on
// request. The handlers are stateless: each append reads the archive file
// and continues it where it ends.

// maxPushBody bounds one plan or append request.
const maxPushBody = 24 << 20

// pushTarget opens the archive directory a push request names, answering
// the request itself when it cannot.
func (g *Gateway) pushTarget(w http.ResponseWriter, r *http.Request, key, agent, project string) (*crypto.Box, string, string, bool) {
	w.Header().Set("Cache-Control", "no-store")
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	p, err := g.cp.Authenticate(r.Context(), token)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, "", "", false
	}
	if len(p.AllowedAgents) > 0 && !slices.Contains(p.AllowedAgents, agent) {
		http.Error(w, "agent is not allowed", http.StatusForbidden)
		return nil, "", "", false
	}
	if !archiveAgent(agent) {
		http.Error(w, "unsupported transcript agent", http.StatusBadRequest)
		return nil, "", "", false
	}
	if !projectKeyRe.MatchString(project) {
		http.Error(w, "bad project key", http.StatusBadRequest)
		return nil, "", "", false
	}
	box, userDir, status := g.archiveKey(r.Context(), p.UserID, key)
	if box == nil {
		if status == proto.TranscriptsKeyStale {
			http.Error(w, "transcript key is out of date: run `sub login`", http.StatusForbidden)
		} else {
			http.Error(w, "this server keeps no transcript archive for this key", http.StatusNotFound)
		}
		return nil, "", "", false
	}
	return box, filepath.Join(userDir, agent, project), p.UserID, true
}

func (g *Gateway) handleTranscriptsPlan(w http.ResponseWriter, r *http.Request) {
	var req proto.TranscriptsPlanRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPushBody)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if err := validTranscriptHello(&proto.TranscriptHello{Project: req.Project, Files: req.Files}); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	box, dir, _, ok := g.pushTarget(w, r, req.Key, req.Agent, req.Project)
	if !ok {
		return
	}
	t := &transcripts{agent: req.Agent, project: req.Project, dir: dir, box: box}
	out := proto.TranscriptsPlanResponse{Status: proto.TranscriptsOn}
	for _, f := range req.Files {
		var cloud []byte
		if _, err := os.Stat(t.archPath(f.SessionID, f.Subpath)); err == nil {
			plain, _, err := readArchive(box, t.archPath(f.SessionID, f.Subpath), t.aadName(f.SessionID, f.Subpath))
			if err != nil {
				continue // unreadable: left as it is
			}
			cloud = plain
		}
		if f.Size <= int64(len(cloud)) || f.Size > maxTranscriptBytes {
			continue
		}
		n := proto.TranscriptNeed{SessionID: f.SessionID, Subpath: f.Subpath, Offset: int64(len(cloud))}
		if len(cloud) > 0 {
			n.PrefixSHA256 = hexSHA(cloud)
		}
		out.Need = append(out.Need, n)
	}
	writeJSON(w, out)
}

func (g *Gateway) handleTranscriptsAppend(w http.ResponseWriter, r *http.Request) {
	var req proto.TranscriptsAppendRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPushBody)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if proto.ValidSessionID(req.SessionID) != nil || (req.Subpath != "" && proto.ValidSubpath(req.Subpath) != nil) || req.Offset < 0 {
		http.Error(w, "bad session file", http.StatusBadRequest)
		return
	}
	box, dir, userID, ok := g.pushTarget(w, r, req.Key, req.Agent, req.Project)
	if !ok {
		return
	}
	data, err := decodeUpload(&proto.TranscriptUploadPayload{DataB64: req.DataB64, Encoding: req.Encoding}, maxTranscriptBytes-req.Offset)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	i := bytes.LastIndexByte(data, '\n')
	if i < 0 {
		http.Error(w, "no complete line", http.StatusBadRequest)
		return
	}
	data = data[:i+1]

	// One push at a time, and never into a project a session of this user
	// is writing: its tail keeps the archive's length in memory.
	g.pushMu.Lock()
	defer g.pushMu.Unlock()
	if g.projectLive(userID, dir) {
		http.Error(w, "a session of yours is running in this project: sync when it ends", http.StatusConflict)
		return
	}
	t := &transcripts{agent: req.Agent, project: req.Project, dir: dir}
	path, name := t.archPath(req.SessionID, req.Subpath), t.aadName(req.SessionID, req.Subpath)
	var plainLen, encLen int64
	if _, err := os.Stat(path); err == nil {
		plain, n, err := readArchive(box, path, name)
		if err != nil {
			internalError(w, "transcripts append", err)
			return
		}
		plainLen, encLen = int64(len(plain)), n
	} else if !errors.Is(err, fs.ErrNotExist) {
		internalError(w, "transcripts append", err)
		return
	}
	if plainLen != req.Offset {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(proto.TranscriptsAppendResponse{Offset: plainLen})
		return
	}
	if _, err := appendArchive(box, path, name, encLen, plainLen, data); err != nil {
		internalError(w, "transcripts append", err)
		return
	}
	writeJSON(w, proto.TranscriptsAppendResponse{Offset: plainLen + int64(len(data))})
}

// projectLive reports whether a session of userID archives into dir.
func (g *Gateway) projectLive(userID, dir string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, s := range g.sessions {
		if s.userID == userID && s.ts != nil && s.ts.box != nil && s.ts.dir == dir {
			return true
		}
	}
	return false
}
