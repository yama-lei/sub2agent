package server

import (
	"encoding/json"
	"errors"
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
}

// nativeCommand reports whether text, which starts with a slash, is a command
// the tenant may run. A skill's name is not checked: the harness holds only
// the ones synced from the tenant's project.
func nativeCommand(text string) bool {
	text = strings.TrimSpace(text)
	if text == "/compact" {
		return true
	}
	skill, ok := strings.CutPrefix(text, "/skill:")
	return ok && skill != "" && !unicode.IsSpace([]rune(skill)[0])
}

func (s *Session) hasHistory() bool { return s.keep != "" || (s.ts != nil && s.ts.box != nil) }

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
				if strings.HasPrefix(strings.TrimSpace(part.Text), "/") && !nativeCommand(part.Text) {
					ok = false
				}
			} else if part.Type != "image" {
				ok = false
			}
		}
		if line := strings.TrimSpace(body.String()); strings.HasPrefix(line, "/") && !nativeCommand(line) {
			ok = false
		}
		if ok {
			n.turn = key
		}
	case "session/set_config_option":
		ok = bound && n.turn == "" && (p.ConfigID == "model" || p.ConfigID == "thinking" || p.ConfigID == "thinkingLevel")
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
				AvailableCommands []struct {
					Name, Description string
					Input             json.RawMessage
				}
			}
		}
		if json.Unmarshal(m.Params, &p) != nil {
			return nil
		}
		if p.Update.SessionUpdate == "available_commands_update" {
			var commands = []map[string]any{}
			for _, cmd := range p.Update.AvailableCommands {
				if cmd.Name == "compact" {
					commands = append(commands, map[string]any{"name": "compact", "description": "Compress context"})
				} else if strings.HasPrefix(cmd.Name, "skill:") && nativeCommand("/"+cmd.Name) {
					skill := map[string]any{"name": cmd.Name, "description": cmd.Description}
					if len(cmd.Input) > 0 {
						skill["input"] = cmd.Input
					}
					commands = append(commands, skill)
				}
			}
			return acp.Encode(acp.Notification("session/update", map[string]any{"sessionId": p.SessionID, "update": map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": commands}}))
		}
	}
	return raw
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
		if (provider != "openai" && provider != "anthropic") || entry.Type != "api_key" || entry.Key == "" || strings.ContainsAny(entry.Key, "\r\n\x00") {
			return invalid
		}
		lease.Env = map[string]string{strings.ToUpper(provider) + "_API_KEY": entry.Key}
	}
	lease.Credentials = nil
	return nil
}
