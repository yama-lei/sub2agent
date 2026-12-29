package server

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/yama-lei/sub2agent/internal/acp"
	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/sandbox"
	"github.com/yama-lei/sub2agent/internal/shim"
)

// One active native thread per sandbox keeps the stdio shim attributable.
// Only an outstanding permission for that thread may release a parked call.
type nativeControl struct {
	mu                     sync.Mutex
	session, opening, turn string
	cancelling             bool
	pending                map[string]shim.Call
	// opencode: the calls of its todo tool, shown as the plan, and that plan.
	todos map[string]bool
	plan  string
}

// opencode keeps its sessions in a database, which is not carried over.
func (s *Session) hasHistory() bool {
	return s.agent != "opencode" && (s.keep != "" || (s.ts != nil && s.ts.box != nil))
}

// A commandInfo is a command as ACP lists it.
type commandInfo struct {
	Name        string        `json:"name"`
	Description string        `json:"description"`
	Input       *commandInput `json:"input,omitempty"`
}
type commandInput struct {
	Hint string `json:"hint"`
}

// nativeCommands are the commands of an agent that a client may use.
func nativeCommands(agent string) []commandInfo {
	compact := commandInfo{Name: "compact", Description: "Compress context"}
	if agent != "opencode" {
		return []commandInfo{compact}
	}
	return []commandInfo{
		{Name: "init", Description: "Set up AGENTS.md", Input: &commandInput{Hint: "[what matters]"}},
		{Name: "review", Description: "Review changes, by default those not committed", Input: &commandInput{Hint: "[commit | branch | pr]"}},
		compact,
	}
}

// isSkillCommand reports whether a command's name is that of a skill in pi or
// omp. Which skill is not checked: they hold only the ones synced from the
// tenant's project, and add what follows the name to its text as it is.
func isSkillCommand(agent, name string) bool {
	return (agent == "pi" || agent == "omp") && strings.HasPrefix(name, "skill:") && name != "skill:"
}

// commandLine trims what any agent may trim before it looks for a command.
func commandLine(text string) string {
	return strings.TrimFunc(text, func(r rune) bool { return unicode.IsSpace(r) || r == '\uFEFF' })
}

// commandAllowed checks a text that an agent may take for a command.
// opencode puts what follows the name into a template, where some marks run
// a program or read a file next to the account's key.
func commandAllowed(agent, line string) bool {
	name, args := strings.TrimPrefix(line, "/"), ""
	if i := strings.IndexFunc(name, unicode.IsSpace); i >= 0 {
		name, args = name[:i], name[i:]
	}
	if isSkillCommand(agent, name) {
		return true
	}
	known := slices.ContainsFunc(nativeCommands(agent), func(c commandInfo) bool {
		return c.Name == name && (args == "" || c.Input != nil)
	})
	return known && !strings.ContainsFunc(args, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune(" ._/:#~^-+=,?", r)
	})
}

func (s *Session) askNative(c shim.Call) {
	n := s.native
	nonce, err := crypto.RandomHex(16)
	n.mu.Lock()
	if err != nil || n.cancelling || n.turn == "" || n.session == "" || len(n.pending) >= maxMCPRequests {
		n.mu.Unlock()
		_ = s.bridge.Answer(mcpFailure(c.ID, "no active prompt or approval capacity"))
		return
	}
	session := n.session
	id := "sub-tool-" + nonce
	n.pending["s:"+id] = c
	n.mu.Unlock()
	raw, _ := json.Marshal(id)
	s.emitACP(acp.Encode(acp.Request(raw, "session/request_permission", map[string]any{
		"sessionId": session, "toolCall": map[string]any{"toolCallId": id, "title": "Run " + c.Name + " on your machine", "kind": "other", "status": "pending", "rawInput": c.Arguments},
		"options": []map[string]string{{"optionId": "once", "kind": "allow_once", "name": "Allow once"}, {"optionId": "deny", "kind": "reject_once", "name": "Deny"}},
	})))
}

func (s *Session) nativeInput(raw []byte) bool {
	m, err := acp.Parse(raw)
	if err != nil {
		return false
	}
	n := s.native
	key := acp.IDKey(m.ID)
	if m.IsResponse() && strings.HasPrefix(key, "s:sub-tool-") {
		n.mu.Lock()
		c, ok := n.pending[key]
		delete(n.pending, key)
		n.mu.Unlock()
		if ok {
			var p struct {
				Outcome struct{ Outcome, OptionID string }
			}
			if m.Error == nil && json.Unmarshal(m.Result, &p) == nil && p.Outcome.Outcome == "selected" && p.Outcome.OptionID == "once" {
				s.dispatchTool(c)
			} else {
				_ = s.bridge.Answer(mcpFailure(c.ID, "permission denied"))
			}
		}
		return false
	}
	if m.IsResponse() || m.Method == "initialize" {
		return true
	}
	var p struct {
		SessionID, ConfigID string
		Prompt              []struct{ Type, Text string }
	}
	if json.Unmarshal(m.Params, &p) != nil {
		if m.IsRequest() {
			s.emitACP(acp.Encode(acp.ErrorResponse(m.ID, acp.CodeInvalidParams, "invalid ACP parameters")))
		}
		return false
	}
	n.mu.Lock()
	bound := p.SessionID != "" && p.SessionID == n.session
	ok := false
	switch m.Method {
	case "session/new", "session/load":
		ok = n.session == "" && n.opening == "" && ((m.Method == "session/new" && p.SessionID == "") || (m.Method == "session/load" && isUUID(p.SessionID) && s.hasHistory()))
		if ok {
			n.opening = key
			n.session = p.SessionID
		}
	case "session/prompt":
		ok = bound && n.opening == "" && n.turn == ""
		var body strings.Builder
		for _, part := range p.Prompt {
			if part.Type == "text" {
				body.WriteString(part.Text)
				if line := commandLine(part.Text); strings.HasPrefix(line, "/") && !commandAllowed(s.agent, line) {
					ok = false
				}
			} else if part.Type != "image" {
				ok = false
			}
		}
		if line := commandLine(body.String()); strings.HasPrefix(line, "/") && !commandAllowed(s.agent, line) {
			ok = false
		}
		if ok {
			n.turn = key
		}
	case "session/set_config_option":
		ok = bound && n.turn == "" && (p.ConfigID == "model" || p.ConfigID == "thinking" || p.ConfigID == "thinkingLevel" ||
			s.agent == "opencode" && (p.ConfigID == "effort" || p.ConfigID == "mode"))
	case "session/close", "session/cancel":
		ok = bound
		if ok && n.turn != "" {
			n.cancelling = true
			for id, c := range n.pending {
				delete(n.pending, id)
				_ = s.bridge.Answer(mcpFailure(c.ID, "cancelled"))
			}
		}
	}
	n.mu.Unlock()
	if !ok && m.IsRequest() {
		s.emitACP(acp.Encode(acp.ErrorResponse(m.ID, acp.CodeInvalidParams, "unsupported or unbound cloud operation")))
	}
	return ok
}

func (s *Session) nativeOutput(raw []byte) []byte {
	m, err := acp.Parse(raw)
	if err != nil {
		return nil
	}
	n := s.native
	if m.IsResponse() {
		key := acp.IDKey(m.ID)
		n.mu.Lock()
		if key == n.opening {
			n.opening = ""
			var p struct{ SessionID string }
			if m.Error != nil || json.Unmarshal(m.Result, &p) != nil {
				n.session = ""
			} else if p.SessionID != "" {
				n.session = p.SessionID
			}
		}
		if key == n.turn {
			n.turn = ""
			n.cancelling = false
			for id, c := range n.pending {
				delete(n.pending, id)
				_ = s.bridge.Answer(mcpFailure(c.ID, "prompt ended"))
			}
		}
		n.mu.Unlock()
		var result map[string]json.RawMessage
		if json.Unmarshal(m.Result, &result) == nil && result["agentCapabilities"] != nil {
			result["authMethods"] = json.RawMessage("[]")
			caps, _ := json.Marshal(map[string]any{"loadSession": s.hasHistory(), "promptCapabilities": map[string]bool{"image": true}, "sessionCapabilities": map[string]any{"close": map[string]any{}}})
			result["agentCapabilities"] = caps
			delete(result, "_meta")
			return acp.Encode(acp.Response(m.ID, result))
		}
	}
	if m.Method == "session/update" {
		var p struct {
			SessionID string
			Update    struct {
				SessionUpdate     string
				AvailableCommands []commandInfo
			}
		}
		if json.Unmarshal(m.Params, &p) != nil {
			return nil
		}
		if p.Update.SessionUpdate == "available_commands_update" {
			commands := []commandInfo{}
			for _, c := range nativeCommands(s.agent) {
				// opencode knows /compact without listing it.
				listed := s.agent == "opencode" && c.Name == "compact"
				for _, cmd := range p.Update.AvailableCommands {
					listed = listed || cmd.Name == c.Name
				}
				if listed {
					commands = append(commands, c)
				}
			}
			for _, cmd := range p.Update.AvailableCommands {
				if isSkillCommand(s.agent, cmd.Name) {
					commands = append(commands, cmd)
				}
			}
			return acp.Encode(acp.Notification("session/update", map[string]any{"sessionId": p.SessionID, "update": map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": commands}}))
		}
		if s.agent == "opencode" {
			if plan, mine := n.opencodeTodos(m.Params); mine {
				if plan == nil {
					return nil
				}
				return acp.Encode(acp.Notification("session/update", map[string]any{"sessionId": p.SessionID, "update": plan}))
			}
		}
	}
	return raw
}

// opencodeTodos turns a call of opencode's todo tool into ACP's plan. mine
// says that it is one; the update is nil if the plan stays as it is.
func (n *nativeControl) opencodeTodos(params json.RawMessage) (update map[string]any, mine bool) {
	var call struct {
		Update struct {
			SessionUpdate, ToolCallID, Title string
			RawInput, RawOutput              json.RawMessage
		}
	}
	if json.Unmarshal(params, &call) != nil {
		return nil, false
	}
	c := call.Update
	kind := c.SessionUpdate
	n.mu.Lock()
	defer n.mu.Unlock()
	if kind == "tool_call" && c.Title == "todowrite" {
		if n.todos == nil {
			n.todos = map[string]bool{}
		}
		n.todos[c.ToolCallID] = true
	}
	if (kind != "tool_call" && kind != "tool_call_update") || !n.todos[c.ToolCallID] {
		return nil, false
	}
	type list []struct{ Content, Status, Priority string }
	var in struct{ Todos list }
	var out struct{ Metadata struct{ Todos list } }
	// What is no list leaves the plan as it is.
	_ = json.Unmarshal(c.RawInput, &in)
	_ = json.Unmarshal(c.RawOutput, &out)
	todos := out.Metadata.Todos
	if todos == nil {
		todos = in.Todos
	}
	if todos == nil {
		return nil, true
	}
	entries := []map[string]string{}
	for _, t := range todos {
		if t.Status == "cancelled" {
			continue // ACP has no word for it.
		}
		if t.Status != "in_progress" && t.Status != "completed" {
			t.Status = "pending"
		}
		if t.Priority != "high" && t.Priority != "low" {
			t.Priority = "medium"
		}
		entries = append(entries, map[string]string{"content": t.Content, "status": t.Status, "priority": t.Priority})
	}
	plan, _ := json.Marshal(entries)
	if string(plan) == n.plan {
		return nil, true
	}
	n.plan = string(plan)
	return map[string]any{"sessionUpdate": "plan", "entries": entries}, true
}

// A dedicated per-account directory can hold a single pi-format provider
// key. OMP uses the corresponding provider environment, never a shared DB.
func nativeAccount(lease *controlplane.AccountLease) error {
	if lease.ConfigDir == "" && len(lease.Credentials) == 0 {
		for k := range lease.Env {
			if len(lease.Env) > 1 || (k != "OPENAI_API_KEY" && k != "ANTHROPIC_API_KEY") {
				return errors.New("unsupported provider environment")
			}
		}
		return nil
	}
	invalid := errors.New("expected a single OpenAI or Anthropic provider in the account auth.json")
	data := lease.Credentials[sandbox.PiAuthFile]
	if len(data) == 0 {
		var err error
		data, err = sandbox.ReadCredential(lease.ConfigDir, "auth.json")
		if err != nil {
			return invalid
		}
	}
	var auth map[string]struct{ Type, Key string }
	if json.Unmarshal(data, &auth) != nil || len(auth) != 1 {
		return invalid
	}
	for provider, entry := range auth {
		if (provider != "openai" && provider != "anthropic") || (entry.Type != "api_key" && entry.Type != "api") || entry.Key == "" || strings.ContainsAny(entry.Key, "\r\n\x00") {
			return invalid
		}
		lease.Env = map[string]string{strings.ToUpper(provider) + "_API_KEY": entry.Key}
	}
	lease.Credentials = nil
	return nil
}
