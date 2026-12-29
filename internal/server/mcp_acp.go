package server

// The gateway's ACP hop terminates here. Sandbox processes only ever see a
// fixed stdio shim. They cannot name a registration, inject an ACP envelope
// ID or send a provider response through the normal vendor ACP channel.

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/yama-lei/sub2agent/internal/drivers"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/shim"
)

const (
	mcpLane        = "com.subagent/mcp"
	mcpRevision    = "2026-07-28"
	mcpCapability  = "mcp_over_acp_" + mcpRevision
	maxMCPRequests = 16
)

// A declaration is security-sensitive. Parse exact, unique field names
// rather than encoding/json's case-insensitive, last-key-wins struct rules.
func exactObject(raw json.RawMessage, fields ...string) (map[string]json.RawMessage, error) {
	bad := errors.New("invalid MCP server declaration")
	if !json.Valid(raw) {
		return nil, bad
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return nil, bad
	}
	values := make(map[string]json.RawMessage, len(fields))
	for d.More() {
		k, err := d.Token()
		key, ok := k.(string)
		if err != nil || !ok || values[key] != nil || len(values) >= len(fields) {
			return nil, bad
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil, bad
		}
		values[key] = v
	}
	for _, key := range fields {
		if values[key] == nil {
			return nil, bad
		}
	}
	return values, nil
}

func registration(payload json.RawMessage) (string, error) {
	bad := errors.New("expected one remote ACP MCP server")
	if len(payload) > 1024 {
		return "", bad
	}
	setup, err := exactObject(payload, "mcpServers")
	var servers []json.RawMessage
	if err != nil || json.Unmarshal(setup["mcpServers"], &servers) != nil || len(servers) != 1 {
		return "", bad
	}
	server, err := exactObject(servers[0], "type", "name", "serverId")
	var kind, name, id string
	if err != nil || json.Unmarshal(server["type"], &kind) != nil || kind != "acp" ||
		json.Unmarshal(server["name"], &name) != nil || name != "remote" ||
		json.Unmarshal(server["serverId"], &id) != nil || !registrationID(id) {
		return "", bad
	}
	return id, nil
}

func registrationID(id string) bool {
	_, err := hex.DecodeString(id)
	return err == nil && len(id) == 32 && strings.ToLower(id) == id
}

// One registration for the only provider of an authenticated connection.
// Numeric, increasing outer IDs are independent of the shim's callback IDs.
// The logical IDs are unique in that registration even if the shim restarts.
type mcpProvider struct {
	serverID string
	mu       sync.Mutex
	next     uint64
	calls    map[uint64]string
	seqs     map[uint64]uint64 // the frame of each call
}

func (p *mcpProvider) request(id uint64, method string, params map[string]any) proto.ACPMsgPayload {
	params["_meta"] = map[string]any{
		"io.modelcontextprotocol/protocolVersion":    mcpRevision,
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		"io.modelcontextprotocol/clientInfo":         map[string]string{"name": "sub2agentd", "version": "1"},
	}
	raw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "mcp/message",
		"params": map[string]any{
			"serverId": p.serverID, "requestId": fmt.Sprintf("shim-%d", id),
			"method": method, "params": params,
		},
	})
	return proto.ACPMsgPayload{JSONRPCRaw: raw}
}

// Keep the two different kinds of error distinct right up to the legacy
// adapter. A tool's isError flag, unlike either of these, is a normal result.
type mcpResponse struct {
	JSONRPC string              `json:"jsonrpc"`
	ID      uint64              `json:"id"`
	Method  string              `json:"method"`
	Error   *struct{ Code int } `json:"error"`
	Result  struct {
		Result json.RawMessage     `json:"result"`
		Error  *struct{ Code int } `json:"error"`
	} `json:"result"`
}

func (r *mcpResponse) parse(payload json.RawMessage) error {
	var p proto.ACPMsgPayload
	if json.Unmarshal(payload, &p) != nil || json.Unmarshal(p.JSONRPCRaw, r) != nil ||
		r.JSONRPC != "2.0" || r.Method != "" || r.ID == 0 {
		return errors.New("invalid ACP tool response")
	}
	if r.Error != nil {
		return fmt.Errorf("ACP binding error %d", r.Error.Code)
	}
	if r.Result.Result != nil {
		return nil
	}
	if r.Result.Error != nil {
		return fmt.Errorf("MCP protocol error %d", r.Result.Error.Code)
	}
	return errors.New("missing MCP result")
}

// Only the local tool profile belongs to this registration. Do not accept
// arbitrary names that will become part of a harness option, or allow a
// catalog to claim that one of the write tools is pre-approved.
var mcpToolName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,51}$`)

func validCatalog(tools []proto.MCPToolDef) bool {
	if len(tools) == 0 || len(tools) > 256 {
		return false
	}
	seen := make(map[string]bool, len(tools))
	for _, tool := range tools {
		var schema struct {
			Type string `json:"type"`
		}
		if !mcpToolName.MatchString(tool.Name) || seen[tool.Name] ||
			json.Unmarshal(tool.InputSchema, &schema) != nil || schema.Type != "object" {
			return false
		}
		if hint, ok := tool.Annotations["readOnlyHint"]; ok {
			read, valid := hint.(bool)
			if !valid || read && !slices.Contains(drivers.RemoteReadOnlyTools, tool.Name) {
				return false
			}
		}
		seen[tool.Name] = true
	}
	return true
}

// Discovery completes before the first transcript upload or editor request.
// This setup round trip has no spool or native harness session yet.
func discoverTools(conn *websocket.Conn, payload json.RawMessage) (*mcpProvider, []proto.MCPToolDef, error) {
	id, err := registration(payload)
	if err != nil {
		return nil, nil, err
	}
	provider := &mcpProvider{serverID: id, next: 1, calls: make(map[uint64]string), seqs: make(map[uint64]uint64)}
	env, err := proto.NewEnvelope(proto.FrameACPMsg, 0, 0, mcpLane, provider.request(1, "tools/list", map[string]any{}))
	if err != nil {
		return nil, nil, err
	}
	limit := time.Now().Add(10 * time.Second)
	_ = conn.SetWriteDeadline(limit)
	err = conn.WriteJSON(env)
	_ = conn.SetWriteDeadline(time.Time{})
	if err != nil {
		return nil, nil, errors.New("MCP discovery request failed")
	}
	_ = conn.SetReadDeadline(limit)
	var response proto.Envelope
	if conn.ReadJSON(&response) != nil || response.V != proto.Version || response.Type != proto.FrameACPMsg ||
		response.ID != mcpLane || len(response.Payload) > 1<<20 {
		return nil, nil, errors.New("missing MCP discovery reply")
	}
	var result mcpResponse
	if err := result.parse(response.Payload); err != nil {
		return nil, nil, err
	}
	var list struct {
		Tools []proto.MCPToolDef `json:"tools"`
	}
	if result.ID != 1 || json.Unmarshal(result.Result.Result, &list) != nil || !validCatalog(list.Tools) {
		return nil, nil, errors.New("invalid MCP tool list")
	}
	return provider, list.Tools, nil
}

func mcpFailure(call string, why string) shim.Result {
	content, _ := json.Marshal([]map[string]string{{"type": "text", "text": why}})
	return shim.Result{ID: call, Content: content, IsError: true}
}

func (s *Session) sendMCP(c shim.Call) {
	p := s.mcp
	// One lock over the check, the entry and the frame: cancelOffline sees a
	// call either not at all or with the frame to drop.
	s.writeMu.Lock()
	if s.re != nil {
		s.re.mu.Lock()
		away := s.re.away
		s.re.mu.Unlock()
		if away {
			s.writeMu.Unlock()
			_ = s.bridge.Answer(mcpFailure(c.ID, "the user's machine is not connected: the tool did not run"))
			return
		}
	}
	p.mu.Lock()
	if len(p.calls) >= maxMCPRequests {
		p.mu.Unlock()
		s.writeMu.Unlock()
		_ = s.bridge.Answer(mcpFailure(c.ID, "too many active ACP tool requests"))
		return
	}
	p.next++
	id := p.next
	p.calls[id] = c.ID
	p.mu.Unlock()
	req := p.request(id, "tools/call", map[string]any{"name": c.Name, "arguments": c.Arguments})
	env, err := proto.NewEnvelope(proto.FrameACPMsg, 0, 0, mcpLane, req)
	if err == nil {
		seq := s.emitLocked(env)
		p.mu.Lock()
		if _, open := p.calls[id]; open {
			p.seqs[id] = seq
		}
		p.mu.Unlock()
	}
	s.writeMu.Unlock()
}

// void gives up every open call and returns those the agent waits for. The
// frames of all of them are added to drop.
func (p *mcpProvider) void(drop map[uint64]bool) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var open []string
	for id, call := range p.calls {
		drop[p.seqs[id]] = true
		if call != "" {
			open = append(open, call)
		}
	}
	clear(p.calls)
	clear(p.seqs)
	return open
}

func (s *Session) cancelMCP(callID string) {
	p := s.mcp
	p.mu.Lock()
	var outer uint64
	for id, call := range p.calls {
		if call == callID {
			outer = id
			// Only the outer ID remains reserved. A late answer cannot
			// reach a subsequent shim callback reusing this call ID.
			p.calls[id] = ""
			break
		}
	}
	p.mu.Unlock()
	if outer == 0 {
		return
	}
	// Retain the operation until the provider acknowledges completion.
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "$/cancel_request", "params": map[string]any{"requestId": outer}})
	s.sendControl(proto.FrameACPMsg, mcpLane, proto.ACPMsgPayload{JSONRPCRaw: raw})
}

func (s *Session) answerMCP(payload json.RawMessage) {
	var response mcpResponse
	err := response.parse(payload)
	p := s.mcp
	p.mu.Lock()
	call, ok := p.calls[response.ID]
	delete(p.calls, response.ID)
	delete(p.seqs, response.ID)
	p.mu.Unlock()
	if !ok || call == "" {
		return // late, duplicate or unrelated
	}
	if err != nil {
		_ = s.bridge.Answer(mcpFailure(call, err.Error()))
		return
	}
	var result struct {
		ResultType string          `json:"resultType"`
		Content    json.RawMessage `json:"content"`
		IsError    bool            `json:"isError"`
	}
	if json.Unmarshal(response.Result.Result, &result) != nil || result.ResultType != "complete" ||
		len(result.Content) == 0 || result.Content[0] != '[' {
		_ = s.bridge.Answer(mcpFailure(call, "invalid MCP tool result"))
		return
	}
	_ = s.bridge.Answer(shim.Result{ID: call, Content: result.Content, IsError: result.IsError})
}
