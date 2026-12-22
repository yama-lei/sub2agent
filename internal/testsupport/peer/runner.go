// Package peer implements the sub / sub2agent local runtime: WSS framing,
// raw TTY passthrough, bracketed-paste attachment staging, local clipboard
// responder, and Reverse-MCP execution behind the local policy gate.
package peer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/muesli/cancelreader"
	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/testsupport/tools"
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
	Notices  io.Writer // where session notices go once the terminal is restored; nil means stderr
	// ConfigPath identifies the settings and state protected from remote tools.
	ConfigPath string
}

// Run connects to sub2agentd over WSS, streams raw TTY <-> remote PTY, executes
// Reverse-MCP calls locally, mirrors transcripts locally, and handles reconnect.
func Run(ctx context.Context, cfg config.ClientConfig, opts RunOptions) (int, error) {
	if err := checkConfigured(cfg, opts.ConfigPath); err != nil {
		return 1, err
	}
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

	policy, err := cfg.Policy.ProtectClientState(opts.ConfigPath)
	if err != nil {
		return 1, err
	}
	rt := tools.NewRuntime(opts.Cwd, opts.Agent, cfg.Tools.Profile, policy)
	defer rt.KillBackgroundJobs()

	syncBundle, _ := tools.CollectProjectSync(opts.Cwd, opts.Agent, cfg.Project, rt.Denied)

	var cols, rows uint16 = 120, 40
	var ttyFD int
	isTTY := false
	var modes termModes // what the remote program changed; see reset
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
		// Runs before the restore above: the remote CLI may have turned on
		// modes cooked mode does not undo (kitty keys, bracketed paste...).
		defer func() {
			if r := modes.reset(); r != "" {
				_, _ = io.WriteString(opts.Out, r)
			}
		}()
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

	// bounce makes the remote TUI repaint by nudging its size.
	bounce := func() {
		if cols > 1 {
			_ = sendEnv(proto.FramePTYResize, "", map[string]uint16{"cols": cols - 1, "rows": rows})
			_ = sendEnv(proto.FramePTYResize, "", map[string]uint16{"cols": cols, "rows": rows})
		}
	}
	screen := NewScreen(opts.Out)
	screen.EnablePrediction(cfg.Terminal.Predict, int(cols), int(rows))

	// Dial server WSS with Bearer token.
	hdr := http.Header{}
	if cfg.Token != "" {
		hdr.Set("Authorization", "Bearer "+cfg.Token)
	}
	sessionURL, err := SessionURL(cfg.Server)
	if err != nil {
		return 1, err
	}
	every := cfg.KeepaliveInterval()

	shell := "bash"
	if runtime.GOOS == "windows" {
		shell = "powershell"
	}
	hello := proto.HelloPayload{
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
		Transcripts: transcriptHello(cfg, opts.Agent, opts.Cwd),
	}

	// lastSeq is the highest server seq handled; a reattach asks for what
	// follows it, and a frame at or below it is a replay already seen.
	var lastSeq uint64

	// dial opens a connection, sends hello and reads the welcome. The
	// connection is not yet published to sendEnv.
	dial := func(h proto.HelloPayload) (*websocket.Conn, proto.WelcomePayload, error) {
		var welcome proto.WelcomePayload
		dctx, dcancel := context.WithTimeout(ctx, 3*every)
		defer dcancel()
		c, resp, err := websocket.DefaultDialer.DialContext(dctx, sessionURL, hdr)
		if err != nil {
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			return nil, welcome, explainDial(err, sessionURL, status, opts.ConfigPath)
		}
		env, err := proto.NewEnvelope(proto.FrameHello, 0, 0, "", h)
		if err == nil {
			raw, _ := json.Marshal(env)
			_ = c.SetWriteDeadline(time.Now().Add(3 * every))
			err = c.WriteMessage(websocket.TextMessage, raw)
			_ = c.SetWriteDeadline(time.Time{})
		}
		if err != nil {
			c.Close()
			return nil, welcome, err
		}
		_ = c.SetReadDeadline(time.Now().Add(30*time.Second + 3*every))
		_, wraw, err := c.ReadMessage()
		if err != nil {
			c.Close()
			return nil, welcome, fmt.Errorf("read welcome: %w", err)
		}
		var wenv proto.Envelope
		if err := json.Unmarshal(wraw, &wenv); err != nil {
			c.Close()
			return nil, welcome, err
		}
		if wenv.Type == proto.FrameError {
			var pe struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			_ = json.Unmarshal(wenv.Payload, &pe)
			c.Close()
			return nil, welcome, &rejectedError{code: pe.Code, msg: pe.Message}
		}
		_ = json.Unmarshal(wenv.Payload, &welcome)
		return c, welcome, nil
	}

	// publish makes c the connection sendEnv writes to, with keepalive: a
	// ping every interval, and a read deadline of three intervals that any
	// frame, ping or pong pushes back. A tunnel that keeps the socket open
	// but passes nothing is thus noticed (pinned by
	// TestFrozenTunnelReconnectsAndReplaysOutput).
	publish := func(c *websocket.Conn) (stop func()) {
		alive := func() { _ = c.SetReadDeadline(time.Now().Add(3 * every)) }
		alive()
		c.SetPongHandler(func(string) error { alive(); return nil })
		c.SetPingHandler(func(data string) error {
			alive()
			err := c.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(every))
			if err == websocket.ErrCloseSent {
				return nil
			}
			return err
		})
		writeMu.Lock()
		conn = c
		writeMu.Unlock()
		done := make(chan struct{})
		go func() {
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-t.C:
					if c.WriteControl(websocket.PingMessage, nil, time.Now().Add(every)) != nil {
						_ = c.Close()
						return
					}
				}
			}
		}()
		// Idempotent: the reconnect path unpublishes a dropped connection and
		// may then return without publishing another, so the deferred call
		// runs on an already-unpublished one.
		var once sync.Once
		return func() {
			once.Do(func() {
				close(done)
				writeMu.Lock()
				if conn == c {
					conn = nil
				}
				writeMu.Unlock()
				_ = c.Close()
			})
		}
	}

	c, welcome, err := dial(hello)
	if err != nil {
		var rej *rejectedError
		if errors.As(err, &rej) {
			return 1, fmt.Errorf("server rejected session (%s): %s", rej.code, rej.msg)
		}
		return 1, err
	}
	sessionID := welcome.SessionID
	unpublish := publish(c)
	defer func() { unpublish() }()

	// Immediately push the project sync bundle and local tool schemas,
	// then the transcripts the server asked for.
	if syncBundle != nil {
		_ = sendEnv(proto.FrameSyncBundle, "", syncBundle)
	}
	_ = sendEnv(proto.FrameMCPToolsSync, "", map[string]any{"tools": rt.ToolDefs()})
	mirror := &tools.TranscriptMirror{LocalCwd: opts.Cwd, Agent: opts.Agent}
	answerTranscriptNeeds(welcome.Transcripts, mirror, func(p proto.TranscriptUploadPayload) error {
		return sendEnv(proto.FrameTranscriptUpload, "", p)
	}, addNotice)

	// Replies the session waits on (tool results, clipboard) are kept when
	// the connection is down and sent once it is back.
	var outboxMu sync.Mutex
	var outbox []func() error
	sendReply := func(typ proto.FrameType, id string, payload any) {
		if sendEnv(typ, id, payload) == nil {
			return
		}
		outboxMu.Lock()
		outbox = append(outbox, func() error { return sendEnv(typ, id, payload) })
		outboxMu.Unlock()
	}
	flushOutbox := func() {
		outboxMu.Lock()
		pending := outbox
		outbox = nil
		outboxMu.Unlock()
		for i, f := range pending {
			if f() != nil {
				outboxMu.Lock()
				outbox = append(pending[i:], outbox...)
				outboxMu.Unlock()
				return
			}
		}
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
				screen.Resize(c, r)
				_ = sendEnv(proto.FramePTYResize, "", map[string]uint16{"cols": uint16(c), "rows": uint16(r)})
			}
		})
	}

	// While reconnecting, Ctrl+C or Ctrl+D gives up instead of being lost.
	var reconnecting atomic.Bool
	giveUp := make(chan struct{}, 1)

	// Forward stdin -> pty_in (with bracketed-paste attachment staging).
	// The read is cancelled when Run returns: a goroutine left blocked in
	// Read would swallow the next key typed into whatever reads the
	// terminal after the session (the launcher, §3.6).
	in := opts.In
	readerDone := make(chan struct{})
	if f, ok := opts.In.(*os.File); ok {
		if cr, err := cancelreader.NewReader(f); err == nil {
			in = cr
			// Close only once the reader has left Read: closing under a
			// Read in progress races. A reader that cannot be cancelled
			// (Cancel false), or one still busy after a second, is left to finish
			// on its own.
			defer func() {
				if cr.Cancel() {
					select {
					case <-readerDone:
						_ = cr.Close()
					case <-time.After(time.Second): // stuck sending: leave it
					}
				}
			}()
		}
	}
	go func() {
		defer close(readerDone)
		buf := make([]byte, 8192)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				if reconnecting.Load() {
					if bytes.ContainsAny(chunk, "\x03\x04") {
						select {
						case giveUp <- struct{}{}:
						default:
						}
					}
					continue
				}
				chunk = RewriteBracketedPaste(chunk, stageFile)
				screen.KeyTyped(chunk)
				_ = sendEnv(proto.FramePTYIn, "", map[string]string{
					"data_b64": base64.StdEncoding.EncodeToString(chunk),
				})
			}
			if err != nil {
				return
			}
		}
	}()

	// handle processes one server frame; done reports the session's end.
	handle := func(env proto.Envelope) (exitCode int, done bool) {
		switch env.Type {
		case proto.FramePTYOut:
			var p struct {
				DataB64 string `json:"data_b64"`
			}
			if json.Unmarshal(env.Payload, &p) == nil {
				if data, err := base64.StdEncoding.DecodeString(p.DataB64); err == nil {
					modes.observe(data)
					screen.WritePTY(data)
				}
			}

		case proto.FrameMCPCall:
			var call proto.MCPCallPayload
			if json.Unmarshal(env.Payload, &call) == nil {
				go func(call proto.MCPCallPayload) {
					res := rt.Execute(runCtx, call)
					sendReply(proto.FrameMCPResult, call.CallID, res)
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
					sendReply(proto.FrameClipResp, req.ReqID, map[string]any{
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
			return p.ExitCode, true
		}
		return 0, false
	}

	for {
		_, raw, err := c.ReadMessage()
		if err == nil {
			var env proto.Envelope
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env.Seq != 0 {
				if env.Seq <= lastSeq {
					continue // replayed, already handled
				}
				lastSeq = env.Seq
			}
			if code, done := handle(env); done {
				return code, nil
			}
			continue
		}

		// The connection is gone: reattach to the same session.
		unpublish()
		if ctx.Err() != nil {
			return 1, ctx.Err()
		}
		reconnecting.Store(true)
		screen.Status("connection lost, reconnecting (Ctrl+C gives up)")
		nc, nw, rerr := reconnect(ctx, every, giveUp, func() (*websocket.Conn, proto.WelcomePayload, error) {
			h := hello
			h.SessionID = sessionID
			h.LastServerSeq = lastSeq
			h.Steal = true // the server may not have noticed our old connection is dead
			h.Cols, h.Rows = cols, rows
			h.ResumeID = ""
			if h.Transcripts != nil {
				th := *h.Transcripts
				th.Files = nil // the session's transcripts are already placed
				h.Transcripts = &th
			}
			return dial(h)
		})
		reconnecting.Store(false)
		if rerr != nil {
			addNotice("%v", rerr)
			return 1, nil
		}
		c = nc
		unpublish = publish(c)
		screen.Status("reconnected")
		if nw.Gap {
			addNotice("some output was lost while disconnected; the screen was redrawn")
		}
		flushOutbox()
		bounce() // repaint over the status lines and any lost output
	}
}

// terminalReset turns off what a remote TUI may have turned on and cooked
// mode does not undo: kitty keyboard flags, xterm modifyOtherKeys, bracketed
// paste, focus events, mouse reporting, a hidden cursor and SGR attributes
// (pinned by TestExitResetsTerminalModes). termModes adds leaving the
// alternate screen when the program entered it.
const terminalReset = "\x1b[<u\x1b[>4;0m\x1b[?2004l\x1b[?1004l" +
	"\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?25h\x1b[0m"

// rejectedError is the server's error frame in answer to a hello.
type rejectedError struct{ code, msg string }

func (e *rejectedError) Error() string { return e.code + ": " + e.msg }

func writeStatus(w io.Writer, msg string) {
	_, _ = fmt.Fprintf(w, "\r\n\x1b[2m[sub2agent] %s\x1b[0m\r\n", msg)
}

// reconnectWindow bounds how long sub keeps trying; the server keeps a
// detached session for its idle_hibernate (default 8m).
const reconnectWindow = 10 * time.Minute

// reconnect retries dial with backoff until it succeeds, the server says the
// session is over, the user gives up, or reconnectWindow passes.
func reconnect(ctx context.Context, every time.Duration, giveUp <-chan struct{},
	dial func() (*websocket.Conn, proto.WelcomePayload, error)) (*websocket.Conn, proto.WelcomePayload, error) {
	deadline := time.Now().Add(reconnectWindow)
	wait := every / 4
	if wait > 500*time.Millisecond {
		wait = 500 * time.Millisecond
	}
	for {
		c, w, err := dial()
		if err == nil {
			return c, w, nil
		}
		var rej *rejectedError
		if errors.As(err, &rej) && rej.code != "busy" {
			return nil, w, fmt.Errorf("session ended while disconnected (%s): %s", rej.code, rej.msg)
		}
		if time.Now().After(deadline) {
			return nil, w, fmt.Errorf("could not reconnect within %s: %v", reconnectWindow, err)
		}
		select {
		case <-ctx.Done():
			return nil, w, ctx.Err()
		case <-giveUp:
			return nil, w, errors.New("gave up reconnecting; the remote session ends on its own after the server's idle timeout")
		case <-time.After(wait):
		}
		if wait *= 2; wait > 5*time.Second {
			wait = 5 * time.Second
		}
	}
}
