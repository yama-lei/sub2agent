// Package proto defines the multiplexed WebSocket wire protocol shared
// between sub/sub2agent (client) and sub2agentd (server).
package proto

import "encoding/json"

const Version = 1

// FrameType identifies the logical channel and message kind carried inside
// an Envelope over the single outbound WSS session connection.
type FrameType string

const (
	// Control channel
	FrameHello      FrameType = "hello"
	FrameWelcome    FrameType = "welcome"
	FrameSyncBundle FrameType = "sync_bundle"
	FrameUsage      FrameType = "usage"
	FrameError      FrameType = "error"
	FrameClose      FrameType = "close"

	// PTY channel
	FramePTYIn     FrameType = "pty_in"
	FramePTYOut    FrameType = "pty_out"
	FramePTYResize FrameType = "pty_resize"

	// ACP channel (Phase 3, reserved in v1)
	FrameACPMsg FrameType = "acp_msg"

	// Reverse-MCP channel
	FrameMCPToolsSync FrameType = "mcp_tools_sync"
	FrameMCPCall      FrameType = "mcp_call"
	FrameMCPResult    FrameType = "mcp_result"
	FrameMCPCancel    FrameType = "mcp_cancel"

	// Transcript mirroring & local-first resume channel
	FrameTranscriptSync   FrameType = "transcript_sync"
	FrameTranscriptUpload FrameType = "transcript_upload"

	// Clipboard & attachment staging channel
	FrameClipReq    FrameType = "clip_req"
	FrameClipResp   FrameType = "clip_resp"
	FrameFileStage  FrameType = "file_stage"
	FrameFileStaged FrameType = "file_staged"
)

// Mode selects how the remote CLI session is presented to the client.
type Mode string

const (
	ModePTY Mode = "pty"
	ModeACP Mode = "acp"
)

// Envelope is the top-level JSON frame transmitted on the WebSocket stream.
type Envelope struct {
	V       int             `json:"v"`
	Type    FrameType       `json:"type"`
	Seq     uint64          `json:"seq,omitempty"`
	Ack     uint64          `json:"ack,omitempty"`
	ID      string          `json:"id,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// NewEnvelope marshals payload into a versioned Envelope.
func NewEnvelope(typ FrameType, seq, ack uint64, id string, payload any) (Envelope, error) {
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return Envelope{}, err
		}
		raw = b
	}
	return Envelope{
		V:       Version,
		Type:    typ,
		Seq:     seq,
		Ack:     ack,
		ID:      id,
		Payload: raw,
	}, nil
}

// HelloPayload opens or resumes a remote agent session.
type HelloPayload struct {
	SessionID     string            `json:"session_id,omitempty"`
	Agent         string            `json:"agent"`
	Model         string            `json:"model,omitempty"`
	Mode          Mode              `json:"mode"`
	ToolProfile   string            `json:"tool_profile,omitempty"` // "auto"|"claude"|"codex"|"gemini"|"pi"|"generic"
	Cols          uint16            `json:"cols,omitempty"`
	Rows          uint16            `json:"rows,omitempty"`
	Cwd           string            `json:"cwd"`
	OS            string            `json:"os"`
	Shell         string            `json:"shell"`
	ResumeID      string            `json:"resume_id,omitempty"`
	Steal         bool              `json:"steal,omitempty"`
	LastServerSeq uint64            `json:"last_server_seq,omitempty"`
	EnvMeta       map[string]string `json:"env_meta,omitempty"`
}

// WelcomePayload acknowledges a session start or reconnect.
type WelcomePayload struct {
	SessionID string `json:"session_id"`
	Agent     string `json:"agent"`
	Mode      Mode   `json:"mode"`
	ShadowCwd string `json:"shadow_cwd,omitempty"`
	Resumed   bool   `json:"resumed,omitempty"`
	// Gap is set on a resumed welcome when frames the client asked for
	// (seq > last_server_seq) are no longer spooled: its screen is stale.
	Gap           bool     `json:"gap,omitempty"`
	LastClientSeq uint64   `json:"last_client_seq,omitempty"`
	Capabilities  []string `json:"capabilities,omitempty"`
}

// SyncFile carries one lightweight project instruction/command/agent file.
type SyncFile struct {
	RelPath string `json:"rel_path"`
	Content string `json:"content"`
}

// SyncSkill carries a project skill's SKILL.md and its local sibling file list.
type SyncSkill struct {
	Dir     string   `json:"dir"`
	SkillMD string   `json:"skill_md"`
	Files   []string `json:"files,omitempty"`
}

// SyncBundlePayload ships safe project-level instructions, skills, commands,
// and allowlisted behavioral settings to the server's ephemeral shadow dir.
type SyncBundlePayload struct {
	Instructions []SyncFile     `json:"instructions,omitempty"`
	Skills       []SyncSkill    `json:"skills,omitempty"`
	ExtraFiles   []SyncFile     `json:"extra_files,omitempty"`
	SafeSettings map[string]any `json:"safe_settings,omitempty"`
	GitStatus    string         `json:"git_status,omitempty"`
}

// MCPToolDef mirrors the MCP Tool descriptor sent from client to server.
type MCPToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations map[string]any  `json:"annotations,omitempty"`
}

// MCPCallPayload is pushed from server Reverse-MCP shim to client.
type MCPCallPayload struct {
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// MCPResultPayload returns the local tool execution result to the server shim.
// ACPMsgPayload carries one ACP JSON-RPC message (dev-docs/spec.md §8.3).
type ACPMsgPayload struct {
	JSONRPCRaw json.RawMessage `json:"jsonrpc_raw"`
}

type MCPResultPayload struct {
	CallID  string          `json:"call_id"`
	Content json.RawMessage `json:"content"`
	IsError bool            `json:"is_error,omitempty"`
}

// TranscriptSyncPayload streams incremental session JSONL entries from server
// to client so local native CLIs can see and resume past sessions.
type TranscriptSyncPayload struct {
	Agent     string   `json:"agent"`
	SessionID string   `json:"session_id"`
	Subpath   string   `json:"subpath,omitempty"`
	Offset    int64    `json:"offset"`
	Lines     []string `json:"lines"`
}

// TranscriptUploadPayload seeds the remote sandbox with a local session file
// when resuming a conversation originally run locally or on another node.
type TranscriptUploadPayload struct {
	Agent     string `json:"agent"`
	SessionID string `json:"session_id"`
	Subpath   string `json:"subpath,omitempty"`
	DataB64   string `json:"data_b64"`
}

// UsagePayload reports passive token/cost/rate-limit telemetry to the client.
type UsagePayload struct {
	InputTokens     int64   `json:"input_tokens,omitempty"`
	OutputTokens    int64   `json:"output_tokens,omitempty"`
	CacheRead       int64   `json:"cache_read,omitempty"`
	CacheCreate     int64   `json:"cache_create,omitempty"`
	CostUSD         float64 `json:"cost_usd,omitempty"`
	AccountSwitched bool    `json:"account_switched,omitempty"`
}
