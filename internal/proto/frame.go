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
	// FrameAck confirms the numbered frames up to Envelope.Ack.
	FrameAck FrameType = "ack"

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

	// Machine link of "sub mcp serve" (GET /v1/machine, dev-docs/spec.md §13.20)
	FrameMachineHello FrameType = "machine_hello"
	FrameMachineReady FrameType = "machine_ready"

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
	// Replaces is a session of the same user that this new one takes over
	// from: the server ends it first.
	Replaces string `json:"replaces,omitempty"`
	// Transcripts sets up transcript sync (dev-docs/spec.md §7).
	Transcripts *TranscriptHello `json:"transcripts,omitempty"`
}

// TranscriptHello tells the server how to write transcripts in the
// client's form and, with a key, which of the project's sessions the
// client holds.
type TranscriptHello struct {
	Key              string `json:"key,omitempty"` // base64 KEK from `sub login`; empty: no cloud sync
	Project          string `json:"project,omitempty"`
	Home             string `json:"home,omitempty"`
	RewriteToolNames bool   `json:"rewrite_tool_names,omitempty"`
	// Files are the project's local transcripts, most recent first.
	Files []TranscriptFile `json:"files,omitempty"`
	// ResumeLocal: the client uploads the session hello.resume_id names
	// even when no archive can be opened. Older clients never answer then.
	ResumeLocal bool `json:"resume_local,omitempty"`
}

// TranscriptFile is one local transcript: a session's file, or one nested
// under it (Subpath).
type TranscriptFile struct {
	SessionID string `json:"session_id"`
	Subpath   string `json:"subpath,omitempty"`
	Size      int64  `json:"size"`
	MTime     int64  `json:"mtime"` // unix seconds
}

// Transcript sync status in a welcome.
const (
	TranscriptsOn       = "on"
	TranscriptsOff      = "off"       // no key, or the server keeps no archive
	TranscriptsKeyStale = "key_stale" // the password changed: run `sub login`
)

// TranscriptWelcome answers TranscriptHello: whether the archive is in
// use and which local files the server wants (from Offset on).
type TranscriptWelcome struct {
	Status string           `json:"status"`
	Need   []TranscriptNeed `json:"need,omitempty"`
	// Later lists files the archive has less of than the client: the client
	// uploads them in the background once the session runs.
	Later []TranscriptNeed `json:"later,omitempty"`
	// Gzip is set when the server takes transcript_upload data gzipped
	// (TranscriptUploadPayload.Encoding).
	Gzip bool `json:"gzip,omitempty"`
}

// TranscriptNeed asks for a local file from Offset on; PrefixSHA256 is the
// hex SHA-256 of the server's first Offset bytes, which the client's must
// match.
type TranscriptNeed struct {
	SessionID    string `json:"session_id"`
	Subpath      string `json:"subpath,omitempty"`
	Offset       int64  `json:"offset"`
	PrefixSHA256 string `json:"prefix_sha256,omitempty"`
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
	Gap           bool   `json:"gap,omitempty"`
	LastClientSeq uint64 `json:"last_client_seq,omitempty"`
	// Ended: the agent is gone. The rest of its output follows, and nothing
	// the client sends reaches it.
	Ended bool `json:"ended,omitempty"`
	// Cancelled: the turn was cancelled because the client was away too long.
	Cancelled bool `json:"cancelled,omitempty"`
	// OfflineCancelMS is after how many milliseconds without a client the
	// server cancels the turn. The client stops its tools by then, too.
	OfflineCancelMS int64    `json:"offline_cancel_ms,omitempty"`
	Capabilities    []string `json:"capabilities,omitempty"`
	// Transcripts answers hello.transcripts.
	Transcripts *TranscriptWelcome `json:"transcripts,omitempty"`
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
	// From names the external agent, on a machine link only.
	From string `json:"from,omitempty"`
}

// MachinePath is where "sub mcp serve" connects.
const MachinePath = "/v1/machine"

// MachineHelloPayload offers one folder of a user's machine to the agents
// they connected. Level is "read", "write" or "shell".
type MachineHelloPayload struct {
	MachineID string `json:"machine_id"`
	Name      string `json:"name"`
	OS        string `json:"os"`
	Folder    string `json:"folder"`
	Level     string `json:"level"`
	Version   string `json:"version"`
}

// MachineReadyPayload answers machine_hello.
type MachineReadyPayload struct {
	ID string `json:"id"`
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

// TranscriptSyncPayload streams session JSONL lines, already in the
// client's form, from server to client. The lines are the bytes
// join(Lines, "\n") + "\n", to be appended where the client's file is
// exactly Offset bytes long; PrefixSHA256, when set, is the hex SHA-256 of
// those first Offset bytes (dev-docs/spec.md §7.4).
type TranscriptSyncPayload struct {
	Agent        string   `json:"agent"`
	SessionID    string   `json:"session_id"`
	Subpath      string   `json:"subpath,omitempty"`
	Offset       int64    `json:"offset"`
	PrefixSHA256 string   `json:"prefix_sha256,omitempty"`
	Lines        []string `json:"lines"`
}

// TranscriptUploadPayload sends part of a local transcript the server
// asked for in welcome.transcripts.need (before launch) or .later (while
// the session runs), from Offset on. The last frame of
// a file has Final set, with SHA256 of the whole file, or Skip when the
// client's file does not continue the server's.
type TranscriptUploadPayload struct {
	Agent     string `json:"agent"`
	SessionID string `json:"session_id"`
	Subpath   string `json:"subpath,omitempty"`
	Offset    int64  `json:"offset"`
	DataB64   string `json:"data_b64,omitempty"`
	// Encoding "gzip": DataB64 is this chunk gzipped (only when the welcome
	// set gzip). Offset and SHA256 always count the uncompressed bytes.
	Encoding string `json:"encoding,omitempty"`
	Final    bool   `json:"final,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
	Skip     bool   `json:"skip,omitempty"`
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
