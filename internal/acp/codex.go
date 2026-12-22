package acp

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// CodexBridge speaks ACP to the editor and codex's app-server JSON-RPC to a
// `codex app-server` child (dev-docs/spec.md §8.3). It sees editor messages
// only after ServerPolicy has filtered them.
type CodexBridge struct {
	ShadowDir string
	Model     string
	Version   string
	// Local runs the user's own codex on their machine (Local Host,
	// dev-docs/spec.md §13.2): threads use the session's cwd and the
	// user's codex sandbox settings, and earlier threads can be loaded.
	// Unset (the server): every thread is pinned to ShadowDir, read-only.
	History  bool
	Local    bool
	ToAgent  func([]byte) // one app-server message
	ToClient func([]byte) // one ACP message

	settings map[string]*codexSettings
	mu       sync.Mutex
	nextID   int64
	pending  map[int64]func(*Msg)  // app-server request id -> handler of its response
	turns    map[string]*codexTurn // thread id -> running turn
	asks     map[string]func(*Msg) // our editor request id -> handler of its answer
	always   map[string]bool       // thread id + "\x00" + tool: allowed for the thread
}

type codexTurn struct {
	promptID json.RawMessage
	turnID   string
	cancel   bool
	messages map[string]*strings.Builder // item -> streamed text, nil once complete
}

func (b *CodexBridge) init() {
	if b.pending == nil {
		b.settings = map[string]*codexSettings{}
		b.pending = map[int64]func(*Msg){}
		b.turns = map[string]*codexTurn{}
		b.asks = map[string]func(*Msg){}
		b.always = map[string]bool{}
	}
}

func (b *CodexBridge) reply(m *Msg) { b.ToClient(Encode(m)) }
func (b *CodexBridge) update(threadID string, u any) {
	b.ToClient(Encode(Notification("session/update", map[string]any{"sessionId": threadID, "update": u})))
}

// call sends an app-server request and runs onResp with its response.
func (b *CodexBridge) call(method string, params any, onResp func(*Msg)) {
	b.mu.Lock()
	b.init()
	b.nextID++
	id := b.nextID
	b.pending[id] = onResp
	b.mu.Unlock()
	b.ToAgent(Encode(Request(json.RawMessage(strconv.FormatInt(id, 10)), method, params)))
}

// FromClient handles one filtered editor message.
func (b *CodexBridge) FromClient(raw []byte) {
	m, err := Parse(raw)
	if err != nil {
		return
	}
	if m.IsResponse() {
		key := IDKey(m.ID)
		b.mu.Lock()
		b.init()
		h := b.asks[key]
		delete(b.asks, key)
		b.mu.Unlock()
		if h != nil {
			h(m)
		}
		return
	}
	var p struct {
		SessionID string            `json:"sessionId"`
		Cwd       string            `json:"cwd"`
		Prompt    []json.RawMessage `json:"prompt"`
	}
	_ = json.Unmarshal(m.Params, &p)
	fail := func(err *RPCError) { b.reply(&Msg{JSONRPC: "2.0", ID: m.ID, Error: err}) }
	switch m.Method {
	case "initialize":
		b.call("initialize", map[string]any{
			"clientInfo":   map[string]string{"name": "sub2agent", "title": "sub2agent", "version": b.Version},
			"capabilities": map[string]any{"experimentalApi": true},
		}, func(r *Msg) {
			if r.Error != nil {
				fail(r.Error)
				return
			}
			b.ToAgent(Encode(Notification("initialized", nil)))
			b.reply(Response(m.ID, map[string]any{
				"protocolVersion": 1,
				"agentCapabilities": map[string]any{
					"loadSession":        b.Local || b.History,
					"promptCapabilities": map[string]bool{"image": true, "audio": false, "embeddedContext": true},
				},
				"agentInfo":   map[string]string{"name": "codex (sub2agent)", "version": b.Version},
				"authMethods": []any{},
			}))
		})
	case "session/new":
		params, bad := b.threadParams(p.Cwd)
		if bad != nil {
			fail(bad)
			return
		}
		if b.Model != "" {
			params["model"] = b.Model
		}
		b.call("thread/start", params, func(r *Msg) {
			if r.Error != nil {
				fail(r.Error)
				return
			}
			var res struct {
				Thread struct {
					ID string `json:"id"`
				} `json:"thread"`
			}
			if json.Unmarshal(r.Result, &res) != nil || res.Thread.ID == "" {
				fail(&RPCError{Code: CodeInternal, Message: "codex: thread/start returned no thread"})
				return
			}
			b.reply(Response(m.ID, map[string]any{"sessionId": res.Thread.ID}))
			b.setup(res.Thread.ID, r.Result)
		})
	case "session/load", "session/resume":
		if p.SessionID == "" {
			fail(&RPCError{Code: CodeInvalidParams, Message: "sessionId is required"})
			return
		}
		params, bad := b.threadParams(p.Cwd)
		if bad != nil {
			fail(bad)
			return
		}
		params["threadId"] = p.SessionID
		if b.Model != "" {
			params["model"] = b.Model
		}
		b.call("thread/resume", params, func(r *Msg) {
			if r.Error != nil {
				fail(r.Error)
				return
			}
			b.replay(p.SessionID, r.Result)
			b.reply(Response(m.ID, map[string]any{}))
			b.setup(p.SessionID, r.Result)
		})
	case "session/set_config_option":
		var option struct{ ConfigID, Value string }
		_ = json.Unmarshal(m.Params, &option)
		b.mu.Lock()
		cfg := b.settings[p.SessionID]
		if cfg == nil || b.turns[p.SessionID] != nil || !cfg.set(option.ConfigID, option.Value) {
			b.mu.Unlock()
			fail(&RPCError{Code: CodeInvalidParams, Message: "invalid option or busy session"})
			return
		}
		options := cfg.options()
		b.mu.Unlock()
		b.reply(Response(m.ID, map[string]any{"configOptions": options}))
	case "session/prompt":
		input := codexInput(p.Prompt)
		if len(input) == 0 {
			fail(&RPCError{Code: CodeInvalidParams, Message: "prompt has no text"})
			return
		}
		b.mu.Lock()
		b.init()
		if b.turns[p.SessionID] != nil {
			b.mu.Unlock()
			fail(&RPCError{Code: CodeInvalidRequest, Message: "a prompt is already running in this session"})
			return
		}
		method := "turn/start"
		params := map[string]any{"threadId": p.SessionID, "input": input}
		cfg := b.settings[p.SessionID]
		if len(p.Prompt) == 1 && input[0]["type"] == "text" {
			line, _ := input[0]["text"].(string)
			cmd, args, _ := strings.Cut(strings.TrimSpace(line), " ")
			switch cmd {
			case "/compact":
				if args != "" {
					b.mu.Unlock()
					fail(&RPCError{Code: CodeInvalidParams, Message: "compact takes no arguments"})
					return
				}
				method = "thread/compact/start"
				delete(params, "input")
			case "/plan":
				if cfg == nil || cfg.Model == "" {
					b.mu.Unlock()
					fail(&RPCError{Code: CodeInvalidParams, Message: "Plan unavailable"})
					return
				}
				cfg.Plan = args != "off"
				options := cfg.options()
				b.mu.Unlock()
				b.update(p.SessionID, map[string]any{"sessionUpdate": "config_option_update", "configOptions": options})
				if args == "" || args == "off" {
					b.reply(Response(m.ID, map[string]string{"stopReason": "end_turn"}))
					return
				}
				input[0]["text"] = args
				b.mu.Lock()
				if b.turns[p.SessionID] != nil {
					b.mu.Unlock()
					fail(&RPCError{Code: CodeInvalidRequest, Message: "busy session"})
					return
				}
			case "/review":
				method = "review/start"
				delete(params, "input")
				params["delivery"] = "inline"
				target := map[string]string{"type": "custom", "instructions": "Review the current uncommitted changes on the user's machine using only the remote MCP tools. Do not inspect the shadow directory. " + args}
				if b.Local && args == "" {
					target = map[string]string{"type": "uncommittedChanges"}
				}
				params["target"] = target
			case "/init":
				input[0]["text"] = "Inspect the user's project and create AGENTS.md with build and test instructions. If it exists, propose changes and wait for confirmation before editing."
			case "/skills", "/mcp":
				if cmd == "/skills" && args != "" {
					name, body, _ := strings.Cut(args, " ")
					if cfg == nil || cfg.skills[name] == "" {
						b.mu.Unlock()
						fail(&RPCError{Code: CodeInvalidParams, Message: "select a listed skill"})
						return
					}
					input[0]["text"] = "$" + name + " " + body
					params["input"] = append(input, map[string]any{"type": "skill", "name": name, "path": cfg.skills[name]})
				} else {
					b.mu.Unlock()
					b.catalog(m.ID, p.SessionID, cmd == "/skills")
					return
				}
			}
		}
		if method == "turn/start" && cfg != nil && cfg.Model != "" {
			params["collaborationMode"] = map[string]any{"mode": cfg.mode(), "settings": map[string]any{"model": cfg.Model, "reasoning_effort": cfg.ReasoningEffort, "developer_instructions": nil}}
		}
		t := &codexTurn{promptID: m.ID, messages: make(map[string]*strings.Builder)}
		b.turns[p.SessionID] = t
		b.mu.Unlock()
		b.call(method, params, func(r *Msg) {
			var res struct {
				Turn struct {
					ID string `json:"id"`
				} `json:"turn"`
			}
			_ = json.Unmarshal(r.Result, &res)
			b.mu.Lock()
			if b.turns[p.SessionID] != t {
				b.mu.Unlock()
				return // turn/completed already answered this prompt
			}
			if r.Error != nil {
				delete(b.turns, p.SessionID)
				b.mu.Unlock()
				fail(r.Error)
				return
			}
			if t.turnID != "" {
				b.mu.Unlock()
				return
			}
			t.turnID = res.Turn.ID
			interrupt := t.cancel && t.turnID != ""
			b.mu.Unlock()
			if interrupt {
				b.call("turn/interrupt", map[string]any{"threadId": p.SessionID, "turnId": t.turnID}, func(*Msg) {})
			}
		})
	case "session/cancel":
		b.mu.Lock()
		b.init()
		t := b.turns[p.SessionID]
		var turnID string
		if t != nil {
			t.cancel = true
			turnID = t.turnID
		}
		b.mu.Unlock()
		if turnID != "" {
			b.call("turn/interrupt", map[string]any{"threadId": p.SessionID, "turnId": turnID}, func(*Msg) {})
		}
	case "session/close":
		b.reply(Response(m.ID, map[string]any{}))
	default:
		if m.IsRequest() {
			fail(&RPCError{Code: CodeMethodNotFound, Message: "codex over ACP: " + m.Method + " is not supported"})
		}
	}
}

// threadParams are the thread/start and thread/resume fields that place a
// thread: on the server the shadow dir, read-only, whatever the editor
// sent; locally the session's own absolute cwd and the user's sandbox.
func (b *CodexBridge) threadParams(cwd string) (map[string]any, *RPCError) {
	if !b.Local {
		return map[string]any{"cwd": b.ShadowDir, "sandbox": "read-only"}, nil
	}
	if cwd == "" || !filepath.IsAbs(cwd) {
		return nil, &RPCError{Code: CodeInvalidParams, Message: "cwd must be an absolute path"}
	}
	return map[string]any{"cwd": cwd}, nil
}

// codexInput turns ACP content blocks into app-server user input.
func codexInput(blocks []json.RawMessage) []map[string]any {
	var text strings.Builder
	var out []map[string]any
	for _, raw := range blocks {
		var c struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			MimeType string `json:"mimeType"`
			URI      string `json:"uri"`
			Name     string `json:"name"`
			Resource struct {
				URI  string `json:"uri"`
				Text string `json:"text"`
			} `json:"resource"`
		}
		if json.Unmarshal(raw, &c) != nil {
			continue
		}
		switch c.Type {
		case "text":
			text.WriteString(c.Text)
		case "resource_link":
			fmt.Fprintf(&text, "\n@%s\n", c.URI)
		case "resource":
			if c.Resource.Text != "" {
				fmt.Fprintf(&text, "\n<context uri=%q>\n%s\n</context>\n", c.Resource.URI, c.Resource.Text)
			} else {
				fmt.Fprintf(&text, "\n@%s\n", c.Resource.URI)
			}
		case "image":
			if c.Data != "" && strings.HasPrefix(c.MimeType, "image/") {
				out = append(out, map[string]any{"type": "image", "url": "data:" + c.MimeType + ";base64," + c.Data})
			}
		}
	}
	if s := text.String(); strings.TrimSpace(s) != "" {
		out = append([]map[string]any{{"type": "text", "text": s, "text_elements": []any{}}}, out...)
	}
	return out
}

// FromAgent handles one app-server message.
// parseAppServer reads one app-server message. app-server leaves out the
// "jsonrpc" member that ACP requires; everything else is checked as usual.
func parseAppServer(raw []byte) (*Msg, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	if _, ok := obj["jsonrpc"]; !ok {
		obj["jsonrpc"] = json.RawMessage(`"2.0"`)
		raw, _ = json.Marshal(obj)
	}
	return Parse(raw)
}

// FromAgent handles one message from app-server.
func (b *CodexBridge) FromAgent(raw []byte) {
	m, err := parseAppServer(raw)
	if err != nil {
		return
	}
	switch {
	case m.IsResponse():
		id, err := strconv.ParseInt(strings.TrimSpace(string(m.ID)), 10, 64)
		if err != nil {
			return
		}
		b.mu.Lock()
		b.init()
		h := b.pending[id]
		delete(b.pending, id)
		b.mu.Unlock()
		if h != nil {
			h(m)
		}
	case m.IsRequest():
		if m.Method == "item/tool/requestUserInput" {
			b.questions(m)
			return
		}
		if m.Method == "mcpServer/elicitation/request" && b.askRemoteApproval(m) {
			return
		}
		if b.Local && b.askHarnessApproval(m) {
			return
		}
		b.ToAgent(Encode(codexRefusal(m)))
	default:
		b.notification(m)
	}
}

// codexApprovalID marks the bridge's own requests to the editor.
const codexApprovalID = "codex-approval-"

// askRemoteApproval turns codex's approval for a remote (client-side) MCP
// tool into the editor's permission prompt and answers codex with the
// editor's choice. The driver's approval policy makes this the only question
// codex asks (dev-docs/spec.md §8.1). It reports false for any other
// elicitation, which is then declined.
func (b *CodexBridge) askRemoteApproval(m *Msg) bool {
	var p struct {
		ThreadID   string `json:"threadId"`
		ServerName string `json:"serverName"`
		Meta       struct {
			Kind       string          `json:"codex_approval_kind"`
			ToolName   string          `json:"tool_name"`
			ToolParams json.RawMessage `json:"tool_params"`
		} `json:"_meta"`
	}
	if json.Unmarshal(m.Params, &p) != nil || p.ServerName != "remote" || p.Meta.Kind != "mcp_tool_call" || p.Meta.ToolName == "" || p.ThreadID == "" {
		return false
	}
	answer := func(action string) {
		b.ToAgent(Encode(Response(m.ID, map[string]any{"action": action, "content": nil})))
	}
	always := p.ThreadID + "\x00" + p.Meta.ToolName
	b.mu.Lock()
	b.init()
	if b.always[always] {
		b.mu.Unlock()
		answer("accept")
		return true
	}
	b.nextID++
	id := codexApprovalID + strconv.FormatInt(b.nextID, 10)
	b.asks["s:"+id] = func(r *Msg) {
		var res struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		}
		if r.Error != nil || json.Unmarshal(r.Result, &res) != nil || res.Outcome.Outcome != "selected" {
			answer("decline")
			return
		}
		switch res.Outcome.OptionID {
		case "allow_always":
			b.mu.Lock()
			b.always[always] = true
			b.mu.Unlock()
			answer("accept")
		case "allow_once":
			answer("accept")
		default:
			answer("decline")
		}
	}
	b.mu.Unlock()

	var input any = map[string]any{}
	if len(p.Meta.ToolParams) > 0 {
		input = p.Meta.ToolParams
	}
	b.reply(Request(json.RawMessage(strconv.Quote(id)), "session/request_permission", map[string]any{
		"sessionId": p.ThreadID,
		"toolCall": map[string]any{
			"toolCallId": id,
			"title":      "Run " + p.Meta.ToolName + " on your machine",
			"kind":       toolKind(p.Meta.ToolName),
			"status":     "pending",
			"rawInput":   input,
		},
		"options": []map[string]string{
			{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
			{"optionId": "allow_always", "name": "Always allow " + p.Meta.ToolName + " in this session", "kind": "allow_always"},
			{"optionId": "reject", "name": "Reject", "kind": "reject_once"},
		},
	}))
	return true
}

// askHarnessApproval forwards codex's own command and file-change approvals
// to the editor when the bridge runs the user's codex (Local): the harness
// decides when to ask, sub only carries the question and the answer. It
// reports false for any other request, which is then refused.
func (b *CodexBridge) askHarnessApproval(m *Msg) bool {
	var p struct {
		ThreadID string `json:"threadId"`
		ItemID   string `json:"itemId"`
		Command  string `json:"command"`
		Cwd      string `json:"cwd"`
		Reason   string `json:"reason"`
		Root     string `json:"grantRoot"`
	}
	if json.Unmarshal(m.Params, &p) != nil || p.ThreadID == "" || p.ItemID == "" {
		return false
	}
	var title, kind string
	input := map[string]any{}
	switch m.Method {
	case "item/commandExecution/requestApproval":
		title, kind = "Run a command", "execute"
		if p.Command != "" {
			title = "Run " + p.Command
			input["command"] = p.Command
		}
		if p.Cwd != "" {
			input["cwd"] = p.Cwd
		}
	case "item/fileChange/requestApproval":
		title, kind = "Apply file changes", "edit"
		if p.Root != "" {
			input["grantRoot"] = p.Root
		}
	default:
		return false
	}
	if p.Reason != "" {
		input["reason"] = p.Reason
	}
	answer := func(decision string) {
		b.ToAgent(Encode(Response(m.ID, map[string]any{"decision": decision})))
	}
	b.mu.Lock()
	b.init()
	b.nextID++
	id := codexApprovalID + strconv.FormatInt(b.nextID, 10)
	b.asks["s:"+id] = func(r *Msg) {
		var res struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		}
		if r.Error != nil || json.Unmarshal(r.Result, &res) != nil || res.Outcome.Outcome != "selected" {
			answer("decline")
			return
		}
		switch res.Outcome.OptionID {
		case "allow_always":
			answer("acceptForSession")
		case "allow_once":
			answer("accept")
		default:
			answer("decline")
		}
	}
	b.mu.Unlock()
	b.reply(Request(json.RawMessage(strconv.Quote(id)), "session/request_permission", map[string]any{
		"sessionId": p.ThreadID,
		"toolCall": map[string]any{
			"toolCallId": p.ItemID,
			"title":      title,
			"kind":       kind,
			"status":     "pending",
			"rawInput":   input,
		},
		"options": []map[string]string{
			{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
			{"optionId": "allow_always", "name": "Allow for this session", "kind": "allow_always"},
			{"optionId": "reject", "name": "Reject", "kind": "reject_once"},
		},
	}))
	return true
}

// codexRefusal answers an app-server request: harness-side actions, user
// input and account changes are never offered to the tenant.
func codexRefusal(m *Msg) *Msg {
	switch m.Method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		return Response(m.ID, map[string]string{"decision": "decline"})
	case "applyPatchApproval", "execCommandApproval":
		return Response(m.ID, map[string]string{"decision": "denied"})
	case "mcpServer/elicitation/request":
		return Response(m.ID, map[string]any{"action": "decline", "content": nil})
	}
	return ErrorResponse(m.ID, CodeMethodNotFound, "sub2agent: "+m.Method+" is not available")
}

// Codex can finish an agent message without streaming any or all of it.
// ACP chunks are append-only, so only add a verified continuation and never
// repeat an item, even if a delta arrives after item/completed.
func (b *CodexBridge) messageChunk(thread, turn, item, text string, done bool) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.turns[thread]
	if t == nil || (t.turnID != "" && turn != t.turnID) || item == "" {
		return ""
	}
	prefix, seen := t.messages[item]
	if !seen {
		prefix = new(strings.Builder)
		t.messages[item] = prefix
	} else if prefix == nil {
		return ""
	}
	if done {
		t.messages[item] = nil
		if rest, ok := strings.CutPrefix(text, prefix.String()); ok {
			return rest
		}
		return ""
	}
	if prefix.Len() < MaxMessageBytes {
		prefix.WriteString(text)
	}
	return text
}

func (b *CodexBridge) notification(m *Msg) {
	var p struct {
		ThreadID string    `json:"threadId"`
		TurnID   string    `json:"turnId"`
		ItemID   string    `json:"itemId"`
		Delta    string    `json:"delta"`
		Item     codexItem `json:"item"`
		Turn     struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"turn"`
		Plan []struct {
			Step   string `json:"step"`
			Status string `json:"status"`
		} `json:"plan"`
	}
	if json.Unmarshal(m.Params, &p) != nil || p.ThreadID == "" {
		return
	}
	emit := func(text string) {
		if text != "" {
			b.update(p.ThreadID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": text}})
		}
	}
	switch m.Method {
	case "turn/started":
		b.mu.Lock()
		t := b.turns[p.ThreadID]
		interrupt := false
		if t != nil && t.turnID == "" && p.Turn.ID != "" {
			t.turnID = p.Turn.ID
			interrupt = t.cancel
		}
		b.mu.Unlock()
		if interrupt {
			b.call("turn/interrupt", map[string]string{"threadId": p.ThreadID, "turnId": p.Turn.ID}, func(*Msg) {})
		}
	case "thread/tokenUsage/updated":
		var u struct {
			TokenUsage struct {
				Last               struct{ TotalTokens int64 }
				ModelContextWindow int64
			}
		}
		if json.Unmarshal(m.Params, &u) == nil && u.TokenUsage.ModelContextWindow > 0 && u.TokenUsage.Last.TotalTokens >= 0 {
			b.update(p.ThreadID, map[string]any{"sessionUpdate": "usage_update", "used": u.TokenUsage.Last.TotalTokens, "size": u.TokenUsage.ModelContextWindow})
		}
	case "item/agentMessage/delta":
		emit(b.messageChunk(p.ThreadID, p.TurnID, p.ItemID, p.Delta, false))
	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		b.update(p.ThreadID, map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]string{"type": "text", "text": p.Delta}})
	case "item/started", "item/completed":
		done := m.Method == "item/completed"
		if done && p.Item.Type == "exitedReviewMode" {
			emit(p.Item.Review)
		} else if done && p.Item.Type == "agentMessage" {
			emit(b.messageChunk(p.ThreadID, p.TurnID, p.Item.ID, p.Item.Text, true))
		} else if u := codexToolUpdate(p.Item, done); u != nil {
			b.update(p.ThreadID, u)
		}
	case "turn/plan/updated":
		entries := make([]map[string]string, 0, len(p.Plan))
		for _, s := range p.Plan {
			st := "pending"
			switch s.Status {
			case "inProgress", "in_progress":
				st = "in_progress"
			case "completed":
				st = "completed"
			}
			entries = append(entries, map[string]string{"content": s.Step, "priority": "medium", "status": st})
		}
		b.update(p.ThreadID, map[string]any{"sessionUpdate": "plan", "entries": entries})
	case "turn/completed":
		b.mu.Lock()
		b.init()
		t := b.turns[p.ThreadID]
		if t != nil && (t.turnID == "" || t.turnID == p.Turn.ID) {
			delete(b.turns, p.ThreadID)
		} else {
			t = nil
		}
		b.mu.Unlock()
		if t == nil {
			return
		}
		switch p.Turn.Status {
		case "interrupted":
			b.reply(Response(t.promptID, map[string]string{"stopReason": "cancelled"}))
		case "failed":
			msg := "codex turn failed"
			if p.Turn.Error != nil && p.Turn.Error.Message != "" {
				msg = p.Turn.Error.Message
			}
			b.reply(&Msg{JSONRPC: "2.0", ID: t.promptID, Error: &RPCError{Code: CodeInternal, Message: msg}})
		default:
			b.reply(Response(t.promptID, map[string]string{"stopReason": "end_turn"}))
		}
	}
}

type codexItem struct {
	Review    string          `json:"review"`
	Output    string          `json:"aggregatedOutput"`
	Changes   json.RawMessage `json:"changes"`
	Text      string          `json:"text"`
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Status    string          `json:"status"`
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Result    json.RawMessage `json:"result"`
	Error     json.RawMessage `json:"error"`
	Query     string          `json:"query"`
	Command   string          `json:"command"`
}

// codexToolUpdate renders a tool-like thread item as an ACP tool call.
func codexToolUpdate(it codexItem, done bool) map[string]any {
	if it.ID == "" {
		return nil
	}
	var title, kind string
	var input any
	switch it.Type {
	case "mcpToolCall", "dynamicToolCall":
		title, kind = it.Tool, toolKind(it.Tool)
		if it.Server != "" && it.Server != "remote" {
			title = it.Server + "/" + it.Tool
		}
		if len(it.Arguments) > 0 {
			input = it.Arguments
		}
	case "webSearch":
		title, kind, input = "Web search: "+it.Query, "fetch", map[string]string{"query": it.Query}
	case "commandExecution":
		title, kind, input = it.Command, "execute", map[string]string{"command": it.Command}
	case "contextCompaction":
		title, kind = "Compress context", "other"
	case "fileChange":
		title, kind = "Edit files", "edit"
	default:
		return nil
	}
	if !done {
		u := map[string]any{"sessionUpdate": "tool_call", "toolCallId": it.ID, "title": title, "kind": kind, "status": "in_progress"}
		if input != nil {
			u["rawInput"] = input
		}
		return u
	}
	status := "completed"
	if it.Status == "failed" || it.Status == "declined" || (len(it.Error) > 0 && string(it.Error) != "null") {
		status = "failed"
	}
	u := map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": it.ID, "status": status}
	if len(it.Result) > 0 && string(it.Result) != "null" {
		u["rawOutput"] = it.Result
	} else if len(it.Error) > 0 && string(it.Error) != "null" {
		u["rawOutput"] = it.Error
	} else if it.Output != "" {
		u["rawOutput"] = it.Output
	} else if len(it.Changes) > 0 {
		u["rawOutput"] = it.Changes
	}
	return u
}

// toolKind maps a tool name to an ACP tool kind.
func toolKind(name string) string {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "read") || n == "bashoutput":
		return "read"
	case strings.Contains(n, "edit") || strings.Contains(n, "write") || strings.Contains(n, "patch"):
		return "edit"
	case strings.Contains(n, "exec") || n == "bash" || n == "powershell":
		return "execute"
	case strings.Contains(n, "grep") || strings.Contains(n, "glob") || strings.Contains(n, "list") || strings.Contains(n, "search"):
		return "search"
	case strings.Contains(n, "fetch"):
		return "fetch"
	}
	return "other"
}
