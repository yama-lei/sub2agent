package peer

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/testsupport/tools"
)

// `sub sync` (dev-docs/spec.md §7.6): a session uploads only the
// transcripts it needs, so a project's older local history goes to the
// archive here, when the user asks.

// PushSession is one local session the archive has less of.
type PushSession struct {
	ID    string
	Title string // the first thing the user typed; "" unknown
	Bytes int64  // what is left to send, nested files included
	MTime time.Time
	need  []proto.TranscriptNeed
}

// Pusher uploads one project's local transcripts.
type Pusher struct {
	Server, Token, Key string
	Cwd                string
	Home               string // "" the user's home
	HTTP               *http.Client
}

// NewPusher sets up `sub sync` for cwd from the client config.
func NewPusher(cfg config.ClientConfig, cwd string) (*Pusher, error) {
	if cfg.Token == "" {
		return nil, fmt.Errorf("no API token: run `sub init` first")
	}
	if cfg.Transcript.Key == "" {
		return nil, fmt.Errorf("no transcript key: run `sub login` first")
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return nil, err
	}
	return &Pusher{Server: cfg.Server, Token: cfg.Token, Key: cfg.Transcript.Key, Cwd: abs}, nil
}

func (p *Pusher) home() string {
	if p.Home != "" {
		return p.Home
	}
	h, _ := os.UserHomeDir()
	return h
}

func (p *Pusher) mirror() *tools.TranscriptMirror {
	return &tools.TranscriptMirror{Home: p.home(), LocalCwd: p.Cwd, Agent: "claude"}
}

// Plan lists the project's local sessions the archive has less of, most
// recent first.
func (p *Pusher) Plan(ctx context.Context) ([]PushSession, error) {
	files := tools.LocalTranscripts(p.home(), "claude", p.Cwd, tools.MaxManifestFiles)
	if len(files) == 0 {
		return nil, nil
	}
	m := p.mirror()
	size := map[string]proto.TranscriptFile{}
	for i, f := range files {
		// Only whole lines go up: a half-written last line is not news.
		if path, err := m.NativePath("claude", f.SessionID, f.Subpath); err == nil {
			files[i].Size = completeLen(path, f.Size)
		}
		size[f.SessionID+"/"+f.Subpath] = files[i]
	}
	var out proto.TranscriptsPlanResponse
	err := p.post(ctx, proto.TranscriptsPlanPath, proto.TranscriptsPlanRequest{
		Key: p.Key, Agent: "claude", Project: tools.ClaudeProjectKey(p.Cwd), Files: files,
	}, &out)
	if err != nil {
		return nil, err
	}
	bySID := map[string]*PushSession{}
	var order []string
	for _, n := range out.Need {
		f, ok := size[n.SessionID+"/"+n.Subpath]
		if !ok {
			continue
		}
		s := bySID[n.SessionID]
		if s == nil {
			s = &PushSession{ID: n.SessionID}
			if path, err := m.NativePath("claude", n.SessionID, ""); err == nil {
				s.Title = tools.TranscriptTitle(path, 60)
			}
			bySID[n.SessionID] = s
			order = append(order, n.SessionID)
		}
		s.need = append(s.need, n)
		s.Bytes += f.Size - n.Offset
		if t := time.Unix(f.MTime, 0); t.After(s.MTime) {
			s.MTime = t
		}
	}
	list := make([]PushSession, 0, len(order))
	for _, sid := range order {
		list = append(list, *bySID[sid])
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].MTime.After(list[j].MTime) })
	return list, nil
}

// Push uploads one planned session's files. A file whose start differs
// from the archive's copy is skipped and named in the error.
func (p *Pusher) Push(ctx context.Context, s PushSession, progress func(sent int64)) error {
	m := p.mirror()
	project := tools.ClaudeProjectKey(p.Cwd)
	var sent int64
	var skipped []string
	for _, n := range s.need {
		base := sent
		post := func(off int64, data []byte) (int64, error) {
			var zb bytes.Buffer
			zw := gzip.NewWriter(&zb)
			_, _ = zw.Write(data)
			_ = zw.Close()
			var out proto.TranscriptsAppendResponse
			err := p.post(ctx, proto.TranscriptsAppendPath, proto.TranscriptsAppendRequest{
				Key: p.Key, Agent: "claude", Project: project,
				SessionID: n.SessionID, Subpath: n.Subpath, Offset: off,
				Encoding: "gzip", DataB64: base64.StdEncoding.EncodeToString(zb.Bytes()),
			}, &out)
			return out.Offset, err
		}
		err := m.Push(n, post, func(done int64) {
			sent = base + done
			if progress != nil {
				progress(sent)
			}
		})
		if errors.Is(err, tools.ErrPushDiverged) {
			skipped = append(skipped, filepath.Join(n.SessionID, n.Subpath))
			continue
		}
		if err != nil {
			return err
		}
	}
	if len(skipped) > 0 {
		return fmt.Errorf("%w: %s", tools.ErrPushDiverged, strings.Join(skipped, ", "))
	}
	return nil
}

func (p *Pusher) post(ctx context.Context, path string, in, out any) error {
	addr, err := secretURL(p.Server, path)
	if err != nil {
		return err
	}
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, addr, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.Token)
	req.Header.Set("Content-Type", "application/json")
	hc := p.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch resp.StatusCode {
	case http.StatusOK:
		return json.Unmarshal(raw, out)
	case http.StatusUnauthorized:
		return fmt.Errorf("the server refused the API token")
	case http.StatusNotFound:
		return fmt.Errorf("this server keeps no transcripts (or does not know `sub sync` yet)")
	default:
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
}

// completeLen is where the last whole line of the file's first size bytes
// ends.
func completeLen(path string, size int64) int64 {
	fh, err := os.Open(path)
	if err != nil {
		return size
	}
	defer fh.Close()
	buf := make([]byte, 64<<10)
	for end := size; end > 0; {
		start := max(0, end-int64(len(buf)))
		n, err := fh.ReadAt(buf[:end-start], start)
		if err != nil && n < int(end-start) {
			return size
		}
		if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
			return start + int64(i) + 1
		}
		end = start
	}
	return 0
}
