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
	"strconv"
	"strings"
	"sync"

	"github.com/bayma888/sub2agent/internal/acp"
	"github.com/bayma888/sub2agent/internal/config"
	"github.com/bayma888/sub2agent/internal/proto"
	"github.com/bayma888/sub2agent/internal/tools"
	"github.com/gorilla/websocket"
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
// calls locally, asking the editor when the local policy wants approval.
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

	mirror := &tools.TranscriptMirror{
		LocalCwd:         opts.Cwd,
		ShadowCwd:        welcome.ShadowCwd,
		Agent:            opts.Agent,
		RewriteToolNames: cfg.Transcript.RewriteToolNames,
	}

	ed := &editor{out: opts.Out, waiters: map[string]chan *acp.Msg{}, prompts: map[string]string{}, news: map[string]bool{}}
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

	prompter := ed.prompter(runCtx)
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
					res := rt.Execute(runCtx, call, prompter)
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

	mu      sync.Mutex
	next    int
	waiters map[string]chan *acp.Msg // our permission requests awaiting the editor
	prompts map[string]string        // editor's session/prompt id -> session id, while running
	news    map[string]bool          // editor's session/new ids awaiting the agent
	last    string                   // newest session id seen
}

func (e *editor) write(raw []byte) {
	e.outMu.Lock()
	defer e.outMu.Unlock()
	_, _ = e.out.Write(append(append([]byte{}, raw...), '\n'))
}

// ownID marks ids of requests the client itself sends to the editor.
const ownIDPrefix = "s2a-"

// fromEditor tracks sessions and prompts, answers our own requests, and
// locks the editor's capabilities before the message leaves the machine.
func (e *editor) fromEditor(raw []byte) []byte {
	m, err := acp.Parse(raw)
	if err != nil {
		return raw // the server answers malformed input
	}
	key := acp.IDKey(m.ID)
	if m.IsResponse() && strings.HasPrefix(key, "s:"+ownIDPrefix) {
		e.mu.Lock()
		ch := e.waiters[key]
		delete(e.waiters, key)
		e.mu.Unlock()
		if ch != nil {
			ch <- m
		}
		return nil
	}
	if m.IsRequest() {
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(m.Params, &p)
		e.mu.Lock()
		switch m.Method {
		case "session/prompt":
			e.prompts[key] = p.SessionID
			e.last = p.SessionID
		case "session/load", "session/resume":
			e.last = p.SessionID
		case "session/new", "session/fork":
			e.news[key] = true
		}
		e.mu.Unlock()
	}
	return acp.LockInitialize(raw)
}

// fromAgent applies the client's allowlist and tracks session ids from
// responses.
func (e *editor) fromAgent(raw []byte) (fwd, reply []byte) {
	m, err := acp.Parse(raw)
	if err != nil {
		return nil, nil
	}
	if m.IsRequest() && strings.HasPrefix(acp.IDKey(m.ID), "s:"+ownIDPrefix) {
		// The editor's answer would come back to us, not to the agent.
		return nil, acp.Encode(acp.ErrorResponse(m.ID, acp.CodeInvalidRequest, "sub2agent: request ids starting with "+ownIDPrefix+" are reserved"))
	}
	if m.IsResponse() {
		key := acp.IDKey(m.ID)
		e.mu.Lock()
		delete(e.prompts, key)
		if e.news[key] {
			delete(e.news, key)
			var r struct {
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(m.Result, &r) == nil && r.SessionID != "" {
				e.last = r.SessionID
			}
		}
		e.mu.Unlock()
	}
	return acp.FilterAgent(raw)
}

// session is the session a local approval belongs to: the one with a prompt
// running, else the newest.
func (e *editor) session() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, sid := range e.prompts {
		if sid == e.last {
			return sid
		}
	}
	for _, sid := range e.prompts {
		return sid
	}
	return e.last
}

// prompter asks the editor through session/request_permission. Anything
// but an explicit allow denies the call.
func (e *editor) prompter(ctx context.Context) tools.Prompter {
	return func(callCtx context.Context, req tools.PromptRequest) (tools.ApprovalAction, string) {
		sid := e.session()
		if sid == "" {
			return tools.ApproveDeny, "no ACP session to ask in"
		}
		e.mu.Lock()
		e.next++
		n := e.next
		id := ownIDPrefix + strconv.Itoa(n)
		ch := make(chan *acp.Msg, 1)
		e.waiters["s:"+id] = ch
		e.mu.Unlock()
		defer func() {
			e.mu.Lock()
			delete(e.waiters, "s:"+id)
			e.mu.Unlock()
		}()

		kind := "other"
		input := map[string]string{}
		switch {
		case req.Command != "":
			kind, input["command"] = "execute", req.Command
		case req.IsEdit:
			kind, input["path"] = "edit", req.Path
		case req.Path != "":
			kind, input["path"] = "read", req.Path
		}
		options := []map[string]string{{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"}}
		switch {
		case req.CommandPrefix != "":
			options = append(options, map[string]string{"optionId": "allow_always", "name": "Always allow `" + req.CommandPrefix + "`", "kind": "allow_always"})
		case req.IsEdit:
			options = append(options, map[string]string{"optionId": "allow_always", "name": "Allow edits in this project", "kind": "allow_always"})
		}
		options = append(options, map[string]string{"optionId": "reject", "name": "Reject", "kind": "reject_once"})
		toolCall := map[string]any{
			"toolCallId": ownIDPrefix + "perm-" + strconv.Itoa(n),
			"title":      "sub2agent: " + req.Summary,
			"kind":       kind,
			"status":     "pending",
			"rawInput":   input,
		}
		e.write(acp.Encode(acp.Request(json.RawMessage(strconv.Quote(id)), "session/request_permission", map[string]any{
			"sessionId": sid,
			"toolCall":  toolCall,
			"options":   options,
		})))
		var resp *acp.Msg
		select {
		case resp = <-ch:
		case <-callCtx.Done():
			return tools.ApproveDeny, "cancelled"
		case <-ctx.Done():
			return tools.ApproveDeny, "cancelled"
		}
		if resp.Error != nil {
			return tools.ApproveDeny, "editor: " + resp.Error.Message
		}
		var r struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		}
		if err := json.Unmarshal(resp.Result, &r); err != nil || r.Outcome.Outcome != "selected" {
			return tools.ApproveDeny, "not approved in the editor"
		}
		switch r.Outcome.OptionID {
		case "allow_once":
			return tools.ApproveOnce, ""
		case "allow_always":
			if req.CommandPrefix != "" {
				return tools.ApprovePrefix, ""
			}
			if req.IsEdit {
				return tools.ApproveAcceptEdits, ""
			}
			return tools.ApproveOnce, ""
		}
		return tools.ApproveDeny, "rejected in the editor"
	}
}
