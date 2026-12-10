package client

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"

	"github.com/gorilla/websocket"
	"github.com/yama-lei/sub2agent/internal/acp"
	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/tools"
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
	// ConfigPath names the config file in setup and connection hints.
	ConfigPath string
}

// RunACP tunnels the editor's ACP messages to a remote agent, applies the
// client's own allowlist to the agent's messages, and runs the agent's tool
// calls locally behind the local policy gate. Approvals are the harness's:
// it asks the editor itself (dev-docs/spec.md §8.1).
func RunACP(ctx context.Context, cfg config.ClientConfig, opts ACPOptions) error {
	if err := checkConfigured(cfg, opts.ConfigPath); err != nil {
		return err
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

	rt := tools.NewRuntime(opts.Cwd, opts.Agent, cfg.Tools.Profile, cfg.Policy)
	defer rt.KillBackgroundJobs()
	syncBundle, _ := tools.CollectProjectSync(opts.Cwd, opts.Agent, cfg.Project)

	hdr := http.Header{}
	if cfg.Token != "" {
		hdr.Set("Authorization", "Bearer "+cfg.Token)
	}
	sessionURL, err := SessionURL(cfg.Server)
	if err != nil {
		return err
	}
	conn, resp, err := websocket.DefaultDialer.DialContext(ctx, sessionURL, hdr)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		return explainDial(err, sessionURL, status, opts.ConfigPath)
	}
	defer conn.Close()

	var wsMu sync.Mutex
	sendEnv := func(typ proto.FrameType, id string, payload any) error {
		env, err := proto.NewEnvelope(typ, 0, 0, id, payload)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(env)
		if err != nil {
			return err
		}
		wsMu.Lock()
		defer wsMu.Unlock()
		return conn.WriteMessage(websocket.TextMessage, raw)
	}
	sendACP := func(raw []byte) { _ = sendEnv(proto.FrameACPMsg, "", proto.ACPMsgPayload{JSONRPCRaw: raw}) }

	shell := "bash"
	if runtime.GOOS == "windows" {
		shell = "powershell"
	}
	if err := sendEnv(proto.FrameHello, "", proto.HelloPayload{
		Agent:       opts.Agent,
		Model:       opts.Model,
		Mode:        proto.ModeACP,
		ToolProfile: rt.Profile,
		Cwd:         opts.Cwd,
		OS:          runtime.GOOS,
		Shell:       shell,
		Transcripts: transcriptHello(cfg, opts.Agent, opts.Cwd),
	}); err != nil {
		return err
	}
	_, wraw, err := conn.ReadMessage()
	if err != nil {
		return fmt.Errorf("read welcome: %w", err)
	}
	var wenv proto.Envelope
	if err := json.Unmarshal(wraw, &wenv); err != nil {
		return err
	}
	if wenv.Type == proto.FrameError {
		var pe struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(wenv.Payload, &pe)
		return fmt.Errorf("server rejected session (%s): %s", pe.Code, pe.Message)
	}
	var welcome proto.WelcomePayload
	_ = json.Unmarshal(wenv.Payload, &welcome)
	if syncBundle != nil {
		_ = sendEnv(proto.FrameSyncBundle, "", syncBundle)
	}
	_ = sendEnv(proto.FrameMCPToolsSync, "", map[string]any{"tools": rt.ToolDefs()})

	mirror := &tools.TranscriptMirror{LocalCwd: opts.Cwd, Agent: opts.Agent}
	answerTranscriptNeeds(welcome.Transcripts, mirror, func(p proto.TranscriptUploadPayload) error {
		return sendEnv(proto.FrameTranscriptUpload, "", p)
	}, func(format string, args ...any) { fmt.Fprintf(opts.Log, "sub2agent: "+format+"\n", args...) })

	ed := &editor{out: opts.Out}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Editor -> server.
	go func() {
		defer cancel()
		r := bufio.NewReaderSize(opts.In, 64<<10)
		for {
			line, err := acp.ReadLine(r, acp.MaxMessageBytes)
			if len(strings.TrimSpace(string(line))) > 0 {
				if fwd := ed.fromEditor(line); fwd != nil {
					sendACP(fwd)
				}
			}
			if err != nil {
				_ = sendEnv(proto.FrameClose, "", map[string]string{"reason": "editor closed"})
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
				sendACP(reply)
			}
			if fwd != nil {
				ed.write(fwd)
			}
		case proto.FrameMCPCall:
			var call proto.MCPCallPayload
			if json.Unmarshal(env.Payload, &call) == nil {
				go func(call proto.MCPCallPayload) {
					res := rt.Execute(runCtx, call)
					_ = sendEnv(proto.FrameMCPResult, call.CallID, res)
				}(call)
			}
		case proto.FrameTranscriptSync:
			if cfg.Transcript.MirrorLocal {
				var ts proto.TranscriptSyncPayload
				if json.Unmarshal(env.Payload, &ts) == nil {
					if _, err := mirror.Append(ts); err != nil {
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
	if _, err := acp.Parse(raw); err != nil {
		return nil, nil
	}
	return acp.FilterAgent(raw)
}
