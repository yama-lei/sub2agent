package peer

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/gorilla/websocket"
	"github.com/yama-lei/sub2agent/internal/acp"
	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/testsupport/tools"
)

// ACPOptions parameterizes `sub acp <agent>`: an editor speaks ACP on In and
// Out (dev-docs/spec.md §8.3).
type ACPOptions struct {
	Agent string
	Model string
	Cwd   string
	In    io.Reader
	Out   io.Writer
	Log   io.Writer // diagnostics; never Out, which belongs to the protocol
	// ConfigPath identifies the settings and state protected from remote tools.
	ConfigPath string
	// Reload reads the config again after a sign-in in another process
	// (the terminal login an ACP client runs). Nil re-reads ConfigPath.
	Reload func() (config.ClientConfig, error)
	// Version is reported as agentInfo.version before a cloud connection.
	Version string
}

// replayInitID is the id of the editor's initialize, sent again to the
// remote agent when the tunnel opens after a local initialize.
const replayInitID = `"sub2agent-init"`

func configured(cfg config.ClientConfig) bool { return strings.TrimSpace(cfg.Token) != "" }

// RunACP serves an editor's ACP connection (dev-docs/spec.md §8.3, §13.7).
// It answers initialize and sub2agent's sign-in itself and connects to the
// server only once a key is configured, so a fresh machine can discover how
// to sign in and protected work reports authentication required. Once
// connected it tunnels the editor's messages to the remote agent, applies
// the client's own allowlist to the agent's messages, and runs the agent's
// tool calls locally behind the local policy gate. Approvals are the
// harness's: it asks the editor itself (§8.1).
func RunACP(ctx context.Context, cfg config.ClientConfig, opts ACPOptions) error {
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
	if opts.Log == nil {
		opts.Log = os.Stderr
	}
	if err := proto.ValidAgentName(opts.Agent); err != nil {
		return err
	}
	if opts.Model != "" {
		if err := proto.ValidModel(opts.Model); err != nil {
			return err
		}
	}
	if opts.Reload == nil {
		opts.Reload = func() (config.ClientConfig, error) {
			if opts.ConfigPath == "" {
				return cfg, nil
			}
			return config.LoadClient(opts.ConfigPath)
		}
	}
	reload := func() {
		if c, err := opts.Reload(); err == nil {
			cfg = c
		} else {
			fmt.Fprintf(opts.Log, "sub2agent: reading config: %v\n", err)
		}
	}

	ed := &editor{out: opts.Out}
	r := bufio.NewReaderSize(opts.In, 64<<10)
	var initParams json.RawMessage
	haveInit := false
	for {
		line, rerr := acp.ReadLine(r, acp.MaxMessageBytes)
		if m, perr := acp.Parse(line); len(strings.TrimSpace(string(line))) > 0 && perr == nil && m.IsRequest() {
			switch m.Method {
			case "initialize":
				initParams, haveInit = m.Params, true
				ed.terminal = wantsTerminalAuth(m.Params)
				if configured(cfg) {
					tn, _, err := dialTunnel(ctx, cfg, opts)
					if err == nil {
						ed.mergeInit = acp.IDKey(m.ID)
						return tn.run(r, ed, [][]byte{acp.LockInitialize(line)})
					}
					fmt.Fprintf(opts.Log, "sub2agent: %v\n", err)
				}
				ed.write(localInitialize(m.ID, ed.terminal, opts.Version))
			case "authenticate":
				reload()
				ed.write(authenticateReply(m, cfg, opts.ConfigPath))
			default:
				if !haveInit {
					ed.write(acp.Encode(acp.ErrorResponse(m.ID, acp.CodeInvalidRequest, "initialize first")))
					break
				}
				reload()
				if !configured(cfg) {
					ed.write(acp.Encode(acp.ErrorResponse(m.ID, CodeAuthRequired, setupHint(opts.ConfigPath, nil))))
					break
				}
				tn, status, err := dialTunnel(ctx, cfg, opts)
				if err != nil {
					code := acp.CodeInternal
					if status == http.StatusUnauthorized {
						code = CodeAuthRequired
					}
					ed.write(acp.Encode(acp.ErrorResponse(m.ID, code, err.Error())))
					break
				}
				ed.dropID = acp.IDKey(json.RawMessage(replayInitID))
				replay := acp.LockInitialize(acp.Encode(acp.Request(json.RawMessage(replayInitID), "initialize", initParams)))
				return tn.run(r, ed, [][]byte{replay, line})
			}
		}
		if rerr != nil {
			return nil // the editor closed before any cloud work
		}
	}
}

// authenticateReply answers authenticate before the tunnel opens: only
// sub2agent's own method exists, and it succeeds once a key is configured.
func authenticateReply(m *acp.Msg, cfg config.ClientConfig, path string) []byte {
	var p struct {
		MethodID string `json:"methodId"`
	}
	_ = json.Unmarshal(m.Params, &p)
	if p.MethodID != LoginMethodID {
		return acp.Encode(acp.ErrorResponse(m.ID, acp.CodeInvalidParams, "unknown auth method "+strconv.Quote(p.MethodID)))
	}
	if !configured(cfg) {
		return acp.Encode(acp.ErrorResponse(m.ID, CodeAuthRequired, setupHint(path, nil)))
	}
	return acp.Encode(acp.Response(m.ID, map[string]any{}))
}

// tunnel is an open session with the server in ACP mode.
type tunnel struct {
	ctx    context.Context
	cfg    config.ClientConfig
	opts   ACPOptions
	conn   *websocket.Conn
	wsMu   sync.Mutex
	rt     *tools.Runtime
	mirror *tools.TranscriptMirror
}

func (tn *tunnel) sendEnv(typ proto.FrameType, id string, payload any) error {
	env, err := proto.NewEnvelope(typ, 0, 0, id, payload)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	tn.wsMu.Lock()
	defer tn.wsMu.Unlock()
	return tn.conn.WriteMessage(websocket.TextMessage, raw)
}

func (tn *tunnel) sendACP(raw []byte) {
	_ = tn.sendEnv(proto.FrameACPMsg, "", proto.ACPMsgPayload{JSONRPCRaw: raw})
}

// dialTunnel connects, says hello and reads the welcome. The status is
// the HTTP status of a refused upgrade (401: the key was refused).
func dialTunnel(ctx context.Context, cfg config.ClientConfig, opts ACPOptions) (*tunnel, int, error) {
	policy, err := cfg.Policy.ProtectClientState(opts.ConfigPath)
	if err != nil {
		return nil, 0, err
	}
	hdr := http.Header{}
	if cfg.Token != "" {
		hdr.Set("Authorization", "Bearer "+cfg.Token)
	}
	sessionURL, err := SessionURL(cfg.Server)
	if err != nil {
		return nil, 0, err
	}
	conn, resp, err := websocket.DefaultDialer.DialContext(ctx, sessionURL, hdr)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		return nil, status, explainDial(err, sessionURL, status, opts.ConfigPath)
	}
	rt := tools.NewRuntime(opts.Cwd, opts.Agent, cfg.Tools.Profile, policy)
	tn := &tunnel{ctx: ctx, cfg: cfg, opts: opts, conn: conn, rt: rt}
	fail := func(err error) (*tunnel, int, error) {
		rt.KillBackgroundJobs()
		_ = conn.Close()
		return nil, 0, err
	}
	shell := "bash"
	if runtime.GOOS == "windows" {
		shell = "powershell"
	}
	if err := tn.sendEnv(proto.FrameHello, "", proto.HelloPayload{
		Agent:       opts.Agent,
		Model:       opts.Model,
		Mode:        proto.ModeACP,
		ToolProfile: rt.Profile,
		Cwd:         opts.Cwd,
		OS:          runtime.GOOS,
		Shell:       shell,
		Transcripts: transcriptHello(cfg, opts.Agent, opts.Cwd),
	}); err != nil {
		return fail(err)
	}
	_, wraw, err := conn.ReadMessage()
	if err != nil {
		return fail(fmt.Errorf("read welcome: %w", err))
	}
	var wenv proto.Envelope
	if err := json.Unmarshal(wraw, &wenv); err != nil {
		return fail(err)
	}
	if wenv.Type == proto.FrameError {
		var pe struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(wenv.Payload, &pe)
		return fail(fmt.Errorf("server rejected session (%s): %s", pe.Code, pe.Message))
	}
	var welcome proto.WelcomePayload
	_ = json.Unmarshal(wenv.Payload, &welcome)
	if syncBundle, _ := tools.CollectProjectSync(opts.Cwd, opts.Agent, cfg.Project, rt.Denied); syncBundle != nil {
		_ = tn.sendEnv(proto.FrameSyncBundle, "", syncBundle)
	}
	_ = tn.sendEnv(proto.FrameMCPToolsSync, "", map[string]any{"tools": rt.ToolDefs()})

	tn.mirror = &tools.TranscriptMirror{LocalCwd: opts.Cwd, Agent: opts.Agent}
	answerTranscriptNeeds(welcome.Transcripts, tn.mirror, func(p proto.TranscriptUploadPayload) error {
		return tn.sendEnv(proto.FrameTranscriptUpload, "", p)
	}, func(format string, args ...any) { fmt.Fprintf(opts.Log, "sub2agent: "+format+"\n", args...) })
	return tn, 0, nil
}

// run sends pending editor messages, then relays both ways until the
// editor or the server ends the session.
func (tn *tunnel) run(r *bufio.Reader, ed *editor, pending [][]byte) error {
	defer tn.rt.KillBackgroundJobs()
	defer tn.conn.Close()
	opts, cfg, conn := tn.opts, tn.cfg, tn.conn
	runCtx, cancel := context.WithCancel(tn.ctx)
	defer cancel()
	for _, p := range pending {
		tn.sendACP(p)
	}

	// Editor -> server.
	go func() {
		defer cancel()
		for {
			line, err := acp.ReadLine(r, acp.MaxMessageBytes)
			if len(strings.TrimSpace(string(line))) > 0 {
				if local := ed.localReply(line, cfg, opts.ConfigPath); local != nil {
					ed.write(local)
				} else if fwd := ed.fromEditor(line); fwd != nil {
					tn.sendACP(fwd)
				}
			}
			if err != nil {
				_ = tn.sendEnv(proto.FrameClose, "", map[string]string{"reason": "editor closed"})
				return
			}
		}
	}()
	go func() {
		<-runCtx.Done()
		_ = conn.Close()
	}()

	mirrorRefused := 0
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			if runCtx.Err() != nil {
				return nil
			}
			return fmt.Errorf("connection lost: %w", err)
		}
		var env proto.Envelope
		if json.Unmarshal(raw, &env) != nil {
			continue
		}
		switch env.Type {
		case proto.FrameACPMsg:
			var p proto.ACPMsgPayload
			if json.Unmarshal(env.Payload, &p) != nil {
				continue
			}
			fwd, reply := ed.fromAgent(p.JSONRPCRaw)
			if reply != nil {
				tn.sendACP(reply)
			}
			if fwd != nil {
				ed.write(fwd)
			}
		case proto.FrameMCPCall:
			var call proto.MCPCallPayload
			if json.Unmarshal(env.Payload, &call) == nil {
				go func(call proto.MCPCallPayload) {
					res := tn.rt.Execute(runCtx, call)
					_ = tn.sendEnv(proto.FrameMCPResult, call.CallID, res)
				}(call)
			}
		case proto.FrameTranscriptSync:
			if cfg.Transcript.MirrorLocal {
				var ts proto.TranscriptSyncPayload
				if json.Unmarshal(env.Payload, &ts) == nil {
					if _, err := tn.mirror.Append(ts); err != nil {
						if mirrorRefused++; mirrorRefused == 1 {
							fmt.Fprintf(opts.Log, "sub2agent: transcript mirror refused a server frame: %v\n", err)
						}
					}
				}
			}
		case proto.FrameError:
			var pe struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			_ = json.Unmarshal(env.Payload, &pe)
			fmt.Fprintf(opts.Log, "sub2agent: server error (%s): %s\n", pe.Code, pe.Message)
		case proto.FrameClose:
			var p struct {
				Reason   string `json:"reason"`
				ExitCode int    `json:"exit_code"`
			}
			_ = json.Unmarshal(env.Payload, &p)
			if p.ExitCode != 0 {
				return fmt.Errorf("remote agent exited (%s, code %d)", p.Reason, p.ExitCode)
			}
			return nil
		}
	}
}

// editor is the client's side of the ACP connection to the editor.
type editor struct {
	outMu sync.Mutex
	out   io.Writer
	// terminal: the editor can run a terminal sign-in.
	terminal bool
	// mergeInit is the id of the forwarded initialize, whose result gets
	// sub2agent's sign-in method; dropID is a replayed initialize, whose
	// result the editor already had from sub itself.
	mergeInit, dropID string
}

func (e *editor) write(raw []byte) {
	e.outMu.Lock()
	defer e.outMu.Unlock()
	_, _ = e.out.Write(append(append([]byte{}, raw...), '\n'))
}

// fromEditor locks the editor's capabilities before the message leaves the
// machine.
func (e *editor) fromEditor(raw []byte) []byte {
	return acp.LockInitialize(raw)
}

// fromAgent applies the client's allowlist to the agent's messages.
func (e *editor) fromAgent(raw []byte) (fwd, reply []byte) {
	m, err := acp.Parse(raw)
	if err != nil {
		return nil, nil
	}
	if m.IsResponse() {
		switch acp.IDKey(m.ID) {
		case e.dropID:
			return nil, nil
		case e.mergeInit:
			fwd, reply = acp.FilterAgent(raw)
			if fwd != nil {
				fwd = withLoginMethod(fwd, e.terminal)
			}
			return fwd, reply
		}
	}
	return acp.FilterAgent(raw)
}

// localReply answers sub2agent's own sign-in inside a tunnel; the vendor
// agent never sees it. Nil: forward the message.
func (e *editor) localReply(raw []byte, cfg config.ClientConfig, path string) []byte {
	m, err := acp.Parse(raw)
	if err != nil || !m.IsRequest() || m.Method != "authenticate" {
		return nil
	}
	var p struct {
		MethodID string `json:"methodId"`
	}
	if json.Unmarshal(m.Params, &p) != nil || p.MethodID != LoginMethodID {
		return nil
	}
	return authenticateReply(m, cfg, path)
}
