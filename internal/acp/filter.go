package acp

import (
	"encoding/json"
	"strings"
)

// McpServerStdio is ACP's description of a stdio MCP server.
type McpServerStdio struct {
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
	Env     []EnvVar `json:"env"`
}

// EnvVar is one environment entry of an ACP MCP server.
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ServerPolicy is what the server enforces on messages from the tenant's
// editor before they reach the agent (dev-docs/spec.md §8.3).
type ServerPolicy struct {
	ShadowDir string
	Remote    McpServerStdio // the Reverse-MCP shim, the only MCP server a session gets
	// SessionMeta replaces _meta on session-creating requests (claude's
	// _meta.claudeCode.options). Nil: those requests carry no _meta.
	SessionMeta map[string]any
}

// clientRequests are the editor requests a session may make.
var clientRequests = map[string]bool{
	"initialize":                true,
	"session/new":               true,
	"session/load":              true,
	"session/resume":            true,
	"session/fork":              true,
	"session/list":              true,
	"session/prompt":            true,
	"session/close":             true,
	"session/set_mode":          true,
	"session/set_model":         true,
	"session/set_config_option": true,
}

var clientNotifications = map[string]bool{
	"session/cancel": true,
}

// sessionCreating requests start an agent session in a directory with MCP
// servers: the server picks both.
var sessionCreating = map[string]bool{
	"session/new":    true,
	"session/load":   true,
	"session/resume": true,
	"session/fork":   true,
}

// FilterClient applies the policy to one editor message. fwd is what reaches
// the agent; reply goes back to the editor. Either may be nil.
func (p *ServerPolicy) FilterClient(raw []byte) (fwd, reply []byte) {
	m, err := Parse(raw)
	if err != nil {
		return nil, Encode(ErrorResponse(nil, CodeInvalidRequest, err.Error()))
	}
	switch {
	case m.IsResponse():
		// An answer to the agent's own request (permission, elicitation).
		return raw, nil
	case m.IsNotification():
		if !clientNotifications[m.Method] {
			return nil, nil
		}
	case !clientRequests[m.Method]:
		return nil, Encode(ErrorResponse(m.ID, CodeMethodNotFound, "sub2agent: method "+m.Method+" is not available"))
	}
	params, err := object(m.Params)
	if err != nil {
		if m.IsRequest() {
			return nil, Encode(ErrorResponse(m.ID, CodeInvalidParams, err.Error()))
		}
		return nil, nil
	}
	delete(params, "_meta")
	switch {
	case m.Method == "initialize":
		params["clientCapabilities"] = mustJSON(LockedCapabilities(params["clientCapabilities"]))
	case sessionCreating[m.Method]:
		setJSON(params, "cwd", p.ShadowDir)
		delete(params, "additionalDirectories")
		setJSON(params, "mcpServers", []McpServerStdio{p.Remote})
		if p.SessionMeta != nil {
			setJSON(params, "_meta", p.SessionMeta)
		}
	case m.Method == "session/list":
		setJSON(params, "cwd", p.ShadowDir)
	}
	b, _ := json.Marshal(params)
	m.Params = b
	return Encode(m), nil
}

// LockedCapabilities keeps only the editor's elicitation support and turns
// off its file system and terminal, so all file and shell work stays on
// Reverse-MCP behind the local gate.
func LockedCapabilities(raw json.RawMessage) map[string]any {
	caps := map[string]any{
		"fs":       map[string]bool{"readTextFile": false, "writeTextFile": false},
		"terminal": false,
	}
	var in map[string]json.RawMessage
	if json.Unmarshal(raw, &in) == nil {
		var el map[string]json.RawMessage
		if json.Unmarshal(in["elicitation"], &el) == nil {
			out := map[string]any{}
			for _, k := range []string{"form", "url"} {
				if v, ok := el[k]; ok {
					out[k] = v
				}
			}
			if len(out) > 0 {
				caps["elicitation"] = out
			}
		}
	}
	return caps
}

// agentRequests are the agent requests an editor gets to see.
var agentRequests = map[string]bool{
	"session/request_permission": true,
	"elicitation/create":         true,
}

var agentNotifications = map[string]bool{
	"session/update":       true,
	"elicitation/complete": true,
}

// FilterAgent applies the client's own allowlist to a message from the
// remote agent, whatever the server did. fwd goes to the editor; reply is the
// refusal sent back to the agent.
func FilterAgent(raw []byte) (fwd, reply []byte) {
	m, err := Parse(raw)
	if err != nil {
		return nil, nil
	}
	switch {
	case m.IsResponse():
		return raw, nil
	case m.IsNotification():
		if agentNotifications[m.Method] {
			return raw, nil
		}
		return nil, nil
	case agentRequests[m.Method]:
		return raw, nil
	}
	what := "method " + m.Method
	if strings.HasPrefix(m.Method, "fs/") || strings.HasPrefix(m.Method, "terminal/") {
		what = m.Method + " (files and commands run through the sub2agent tools)"
	}
	return nil, Encode(ErrorResponse(m.ID, CodeMethodNotFound, "sub2agent: "+what+" is not available"))
}

// LockInitialize rewrites an editor's initialize request on the client side;
// other messages pass unchanged.
func LockInitialize(raw []byte) []byte {
	m, err := Parse(raw)
	if err != nil || m.Method != "initialize" || !m.IsRequest() {
		return raw
	}
	params, err := object(m.Params)
	if err != nil {
		return raw
	}
	params["clientCapabilities"] = mustJSON(LockedCapabilities(params["clientCapabilities"]))
	b, _ := json.Marshal(params)
	m.Params = b
	return Encode(m)
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
