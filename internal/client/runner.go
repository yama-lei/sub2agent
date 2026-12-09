package client

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/bayma888/sub2agent/internal/config"
	"github.com/bayma888/sub2agent/internal/crypto"
	"github.com/bayma888/sub2agent/internal/proto"
	"github.com/bayma888/sub2agent/internal/tools"
	"github.com/gorilla/websocket"
	"golang.org/x/term"
)

// RunOptions parameterizes one interactive `sub` session.
type RunOptions struct {
	Agent    string
	Model    string
	Cwd      string
	ResumeID string
	Steal    bool
	In       io.Reader
	Out      io.Writer
	Notices  io.Writer      // where session notices go once the terminal is restored; nil means stderr
	Prompter tools.Prompter // optional override (tests); nil uses Overlay.Prompt
}

// Run connects to sub2agentd over WSS, streams raw TTY <-> remote PTY, executes
// Reverse-MCP calls locally, mirrors transcripts locally, and handles reconnect.
func Run(ctx context.Context, cfg config.ClientConfig, opts RunOptions) (int, error) {
	if opts.Agent == "" {
		opts.Agent = cfg.DefaultAgent
	}
	if opts.Agent == "" {
		opts.Agent = "claude"
	}
	if opts.Cwd == "" {
		opts.Cwd, _ = os.Getwd()
	}
	if opts.In == nil {
		opts.In = os.Stdin
	}
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.Notices == nil {
		opts.Notices = os.Stderr
	}
	if err := proto.ValidAgentName(opts.Agent); err != nil {
		return 1, err
	}
	if opts.Model != "" {
		if err := proto.ValidModel(opts.Model); err != nil {
			return 1, err
		}
	}
	if opts.ResumeID != "" {
		if err := proto.ValidSessionID(opts.ResumeID); err != nil {
			return 1, fmt.Errorf("resume: %w", err)
		}
	}

	// Notices are printed after the deferred terminal restore below has run
	// (defers run last-in first-out), so they never land inside the remote TUI.
	var notices []string
	addNotice := func(format string, args ...any) {
		if len(notices) < 8 {
			notices = append(notices, fmt.Sprintf(format, args...))
		}
	}
	defer func() {
		for _, n := range notices {
			fmt.Fprintf(opts.Notices, "sub2agent: %s\n", n)
		}
	}()

	rt := tools.NewRuntime(opts.Cwd, opts.Agent, cfg.Tools.Profile, cfg.Policy)
	defer rt.KillBackgroundJobs()

	syncBundle, _ := tools.CollectProjectSync(opts.Cwd, opts.Agent, cfg.Project)

	var cols, rows uint16 = 120, 40
	var ttyFD int
	isTTY := false
	if f, ok := opts.In.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		isTTY = true
		ttyFD = int(f.Fd())
		if c, r, err := term.GetSize(ttyFD); err == nil && c > 0 && r > 0 {
			cols, rows = uint16(c), uint16(r)
		}
		oldState, err := term.MakeRaw(ttyFD)
		if err == nil {
			defer func() { _ = term.Restore(ttyFD, oldState) }()
		}
	}

	var writeMu sync.Mutex
	var conn *websocket.Conn
	sendEnv := func(typ proto.FrameType, id string, payload any) error {
		env, err := proto.NewEnvelope(typ, 0, 0, id, payload)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(env)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		if conn == nil {
			return io.ErrClosedPipe
		}
		return conn.WriteMessage(websocket.TextMessage, raw)
	}

	var stageMu sync.Mutex
	stageWaiters := map[string]chan string{}
	stageFile := func(localPath string) (string, error) {
		raw, err := os.ReadFile(localPath)
		if err != nil {
			return "", err
		}
		reqID, _ := crypto.RandomHex(8)
		ch := make(chan string, 1)
		stageMu.Lock()
		stageWaiters[reqID] = ch
		stageMu.Unlock()
		defer func() {
			stageMu.Lock()
			delete(stageWaiters, reqID)
			stageMu.Unlock()
		}()
		if err := sendEnv(proto.FrameFileStage, reqID, map[string]string{
			"req_id":   reqID,
			"filename": filepath.Base(localPath),
			"data_b64": base64.StdEncoding.EncodeToString(raw),
		}); err != nil {
			return "", err
		}
		select {
		case rp := <-ch:
			return rp, nil
		case <-time.After(15 * time.Second):
			return "", fmt.Errorf("file stage timeout")
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	overlay := NewOverlay(opts.Out, func() {
		if cols > 1 {
			_ = sendEnv(proto.FramePTYResize, "", map[string]uint16{"cols": cols - 1, "rows": rows})
			_ = sendEnv(proto.FramePTYResize, "", map[string]uint16{"cols": cols, "rows": rows})
		}
	})
	overlay.EnablePrediction(cfg.Terminal.Predict, int(cols), int(rows))
	prompter := opts.Prompter
	if prompter == nil {
		prompter = overlay.Prompt
	}

	// Dial server WSS with Bearer token.
	hdr := http.Header{}
	if cfg.Token != "" {
		hdr.Set("Authorization", "Bearer "+cfg.Token)
	}
	sessionURL, err := SessionURL(cfg.Server)
	if err != nil {
		return 1, err
	}
	c, resp, err := websocket.DefaultDialer.DialContext(ctx, sessionURL, hdr)
	if err != nil {
		if resp != nil {
			return 1, fmt.Errorf("connect %s (HTTP %d): %w", sessionURL, resp.StatusCode, err)
		}
		return 1, fmt.Errorf("connect %s: %w", sessionURL, err)
	}
	conn = c
	defer c.Close()

	shell := "bash"
	if runtime.GOOS == "windows" {
		shell = "powershell"
	}
	if err := sendEnv(proto.FrameHello, "", proto.HelloPayload{
		Agent:       opts.Agent,
		Model:       opts.Model,
		Mode:        proto.ModePTY,
		ToolProfile: rt.Profile,
		Cols:        cols,
		Rows:        rows,
		Cwd:         opts.Cwd,
		OS:          runtime.GOOS,
		Shell:       shell,
		ResumeID:    opts.ResumeID,
		Steal:       opts.Steal,
	}); err != nil {
		return 1, err
	}

	// Read welcome frame.
	_, wraw, err := c.ReadMessage()
	if err != nil {
		return 1, fmt.Errorf("read welcome: %w", err)
	}
	var wenv proto.Envelope
	if err := json.Unmarshal(wraw, &wenv); err != nil {
		return 1, err
	}
	if wenv.Type == proto.FrameError {
		var pe struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(wenv.Payload, &pe)
		return 1, fmt.Errorf("server rejected session (%s): %s", pe.Code, pe.Message)
	}
	var welcome proto.WelcomePayload
	_ = json.Unmarshal(wenv.Payload, &welcome)

	// Immediately push project sync bundle, local tool schemas, and optional local transcript.
	if syncBundle != nil {
		_ = sendEnv(proto.FrameSyncBundle, "", syncBundle)
	}
	_ = sendEnv(proto.FrameMCPToolsSync, "", map[string]any{"tools": rt.ToolDefs()})
	if opts.ResumeID != "" {
		if raw, err := tools.LoadLocalTranscript("", opts.Agent, opts.Cwd, opts.ResumeID); err == nil && len(raw) > 0 {
			_ = sendEnv(proto.FrameTranscriptUpload, "", proto.TranscriptUploadPayload{
				Agent:     opts.Agent,
				SessionID: opts.ResumeID,
				DataB64:   base64.StdEncoding.EncodeToString(raw),
			})
		}
	}

	mirror := &tools.TranscriptMirror{
		LocalCwd:         opts.Cwd,
		ShadowCwd:        welcome.ShadowCwd,
		Agent:            opts.Agent,
		RewriteToolNames: cfg.Transcript.RewriteToolNames,
	}
	mirrorRefused := 0

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Forward terminal resizes.
	if isTTY {
		var resizeMu sync.Mutex
		watchResize(runCtx, func() {
			c, r, err := term.GetSize(ttyFD)
			if err != nil || c <= 0 || r <= 0 {
				return
			}
			resizeMu.Lock()
			changed := uint16(c) != cols || uint16(r) != rows
			cols, rows = uint16(c), uint16(r)
			resizeMu.Unlock()
			if changed {
				overlay.Resize(c, r)
				_ = sendEnv(proto.FramePTYResize, "", map[string]uint16{"cols": uint16(c), "rows": uint16(r)})
			}
		})
	}

	// Forward stdin -> overlay or pty_in (with bracketed-paste attachment staging).
	go func() {
		buf := make([]byte, 8192)
		for {
			n, err := opts.In.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				if overlay.FeedKey(chunk) {
					continue
				}
				chunk = RewriteBracketedPaste(chunk, stageFile)
				overlay.KeyTyped(chunk)
				_ = sendEnv(proto.FramePTYIn, "", map[string]string{
					"data_b64": base64.StdEncoding.EncodeToString(chunk),
				})
			}
			if err != nil {
				return
			}
		}
	}()

	exitCode := 0
	for {
		_, raw, err := c.ReadMessage()
		if err != nil {
			return exitCode, nil
		}
		var env proto.Envelope
		if json.Unmarshal(raw, &env) != nil {
			continue
		}
		switch env.Type {
		case proto.FramePTYOut:
			var p struct {
				DataB64 string `json:"data_b64"`
			}
			if json.Unmarshal(env.Payload, &p) == nil {
				if data, err := base64.StdEncoding.DecodeString(p.DataB64); err == nil {
					overlay.WritePTY(data)
				}
			}

		case proto.FrameMCPCall:
			var call proto.MCPCallPayload
			if json.Unmarshal(env.Payload, &call) == nil {
				go func(call proto.MCPCallPayload) {
					res := rt.Execute(runCtx, call, prompter)
					_ = sendEnv(proto.FrameMCPResult, call.CallID, res)
				}(call)
			}

		case proto.FrameClipReq:
			var req struct {
				ReqID     string   `json:"req_id"`
				MimeTypes []string `json:"mime_types"`
			}
			if json.Unmarshal(env.Payload, &req) == nil {
				go func() {
					mime, data, empty := ReadLocalClipboard(req.MimeTypes)
					_ = sendEnv(proto.FrameClipResp, req.ReqID, map[string]any{
						"req_id":    req.ReqID,
						"mime_type": mime,
						"data_b64":  base64.StdEncoding.EncodeToString(data),
						"empty":     empty,
					})
				}()
			}

		case proto.FrameFileStaged:
			var p struct {
				ReqID      string `json:"req_id"`
				RemotePath string `json:"remote_path"`
			}
			if json.Unmarshal(env.Payload, &p) == nil {
				stageMu.Lock()
				ch := stageWaiters[p.ReqID]
				stageMu.Unlock()
				if ch != nil {
					select {
					case ch <- p.RemotePath:
					default:
					}
				}
			}

		case proto.FrameTranscriptSync:
			if cfg.Transcript.MirrorLocal {
				var ts proto.TranscriptSyncPayload
				if json.Unmarshal(env.Payload, &ts) == nil {
					if _, err := mirror.Append(ts); err != nil {
						if mirrorRefused++; mirrorRefused == 1 {
							addNotice("transcript mirror refused a server frame: %v", err)
						}
					}
				}
			}

		case proto.FrameClose:
			var p struct {
				ExitCode int `json:"exit_code"`
			}
			_ = json.Unmarshal(env.Payload, &p)
			return p.ExitCode, nil
		}
	}
}
