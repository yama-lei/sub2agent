package acp

import (
	"encoding/json"
	"fmt"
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
	ToAgent   func([]byte) // one app-server message
	ToClient  func([]byte) // one ACP message

	mu      sync.Mutex
	nextID  int64
	pending map[int64]func(*Msg)  // app-server request id -> handler of its response
	turns   map[string]*codexTurn // thread id -> running turn
	asks    map[string]func(*Msg) // our editor request id -> handler of its answer
	always  map[string]bool       // thread id + "\x00" + tool: allowed for the thread
}

type codexTurn struct {
	promptID json.RawMessage
	turnID   string
	cancel   bool
}

func (b *CodexBridge) init() {
	if b.pending == nil {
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
		Prompt    []json.RawMessage `json:"prompt"`
	}
	_ = json.Unmarshal(m.Params, &p)
	fail := func(err *RPCError) { b.reply(&Msg{JSONRPC: "2.0", ID: m.ID, Error: err}) }
	switch m.Method {
	case "initialize":
		b.call("initialize", map[string]any{
			"clientInfo":   map[string]string{"name": "sub2agent", "title": "sub2agent", "version": b.Version},
			"capabilities": map[string]any{"experimentalApi": false},
		}, func(r *Msg) {
			if r.Error != nil {
				fail(r.Error)
				return
			}
			b.ToAgent(Encode(Notification("initialized", nil)))
			b.reply(Response(m.ID, map[string]any{
				"protocolVersion": 1,
				"agentCapabilities": map[string]any{
					"loadSession":        false, // each connection has a fresh home: no earlier threads
					"promptCapabilities": map[string]bool{"image": true, "audio": false, "embeddedContext": true},
				},
				"agentInfo":   map[string]string{"name": "codex (sub2agent)", "version": b.Version},
				"authMethods": []any{},
			}))
		})
	case "session/new":
		params := map[string]any{"cwd": b.ShadowDir, "sandbox": "read-only"}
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
		})
	case "session/load", "session/resume":
		if p.SessionID == "" {
			fail(&RPCError{Code: CodeInvalidParams, Message: "sessionId is required"})
			return
		}
		params := map[string]any{"threadId": p.SessionID, "cwd": b.ShadowDir, "sandbox": "read-only"}
		if b.Model != "" {
			params["model"] = b.Model
		}
		b.call("thread/resume", params, func(r *Msg) {
			if r.Error != nil {
				fail(r.Error)
				return
			}
			b.reply(Response(m.ID, map[string]any{}))
		})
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
		t := &codexTurn{promptID: m.ID}
		b.turns[p.SessionID] = t
		b.mu.Unlock()
		b.call("turn/start", map[string]any{"threadId": p.SessionID, "input": input}, func(r *Msg) {
			if r.Error != nil {
				b.mu.Lock()
				if b.turns[p.SessionID] == t {
					delete(b.turns, p.SessionID)
				}
				b.mu.Unlock()
				fail(r.Error)
				return
			}
			var res struct {
				Turn struct {
					ID string `json:"id"`
				} `json:"turn"`
			}
			_ = json.Unmarshal(r.Result, &res)
			b.mu.Lock()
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
		if m.Method == "mcpServer/elicitation/request" && b.askRemoteApproval(m) {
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

func (b *CodexBridge) notification(m *Msg) {
	var p struct {
		ThreadID string          `json:"threadId"`
		Delta    string          `json:"delta"`
		Item     json.RawMessage `json:"item"`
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
	switch m.Method {
	case "item/agentMessage/delta":
		b.update(p.ThreadID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": p.Delta}})
	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		b.update(p.ThreadID, map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]string{"type": "text", "text": p.Delta}})
	case "item/started", "item/completed":
		if u := codexToolUpdate(p.Item, m.Method == "item/completed"); u != nil {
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

// codexToolUpdate renders a tool-like thread item as an ACP tool call.
func codexToolUpdate(raw json.RawMessage, done bool) map[string]any {
	var it struct {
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
	if json.Unmarshal(raw, &it) != nil || it.ID == "" {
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
