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
	// ConfiguredMCP: the agent already has Remote in its own config, so
	// sessions get an empty server list rather than a second copy.
	ConfiguredMCP bool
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
		servers := []McpServerStdio{}
		if !p.ConfiguredMCP {
			servers = append(servers, p.Remote)
		}
		setJSON(params, "mcpServers", servers)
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

// editorCapabilities is the part of an editor's clientCapabilities a remote
// agent may see. Each entry only changes what the agent shows the editor:
// elicitation modes, compaction and notice updates, boolean config options.
// Everything else is dropped, so an unknown or new capability stays off until
// it is reviewed here: fs and terminal would move file and shell work off
// Reverse-MCP and around the local gate, auth.terminal would run a login
// command on the user's machine, and _meta carries anything at all.
var editorCapabilities = capTree{
	"elicitation": {"form": {}, "url": {}},
	"session": {
		"compaction":    {},
		"notices":       {},
		"configOptions": {"boolean": {}},
	},
}

// capTree names the keys kept at each level of a capability object.
type capTree map[string]capTree

// keep copies the allowed keys of an object, each only when it is an object
// itself; values below them that are not named are dropped.
func (t capTree) keep(raw json.RawMessage) (map[string]any, bool) {
	var in map[string]json.RawMessage
	if json.Unmarshal(raw, &in) != nil || in == nil {
		return nil, false
	}
	out := map[string]any{}
	for key, sub := range t {
		if v, ok := sub.keep(in[key]); ok {
			out[key] = v
		}
	}
	return out, true
}

// LockedCapabilities keeps only the editor capabilities in
// editorCapabilities and turns off its file system and terminal, so all file
// and shell work stays on Reverse-MCP behind the local gate.
func LockedCapabilities(raw json.RawMessage) map[string]any {
	caps := map[string]any{}
	if kept, ok := editorCapabilities.keep(raw); ok {
		caps = kept
	}
	caps["fs"] = map[string]bool{"readTextFile": false, "writeTextFile": false}
	caps["terminal"] = false
	return caps
}

// FreshAgent withdraws, from an agent's initialize answer, its offers to
// load, resume or list earlier sessions and to sign in. Other messages pass
// unchanged.
func FreshAgent(raw []byte) []byte {
	m, err := Parse(raw)
	if err != nil || !m.IsResponse() || m.Error != nil {
		return raw
	}
	var result, caps, sessions map[string]json.RawMessage
	if json.Unmarshal(m.Result, &result) != nil || json.Unmarshal(result["agentCapabilities"], &caps) != nil || caps == nil {
		return raw
	}
	caps["loadSession"] = json.RawMessage("false")
	if json.Unmarshal(caps["sessionCapabilities"], &sessions) == nil && sessions != nil {
		delete(sessions, "list")
		delete(sessions, "resume")
		caps["sessionCapabilities"] = mustJSON(sessions)
	}
	result["agentCapabilities"] = mustJSON(caps)
	result["authMethods"] = json.RawMessage("[]")
	return Encode(Response(m.ID, result))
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
