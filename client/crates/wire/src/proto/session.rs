//! The control channel: opening, describing and ending a session.

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};

use super::{TranscriptHello, TranscriptWelcome, empty, string_enum};

string_enum! {
    /// How the remote session is presented.
    Mode {
        Pty = "pty",
        Acp = "acp",
    }
}

/// Opens or resumes a remote agent session.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct HelloPayload {
    #[serde(skip_serializing_if = "empty")]
    pub session_id: String,
    pub agent: String,
    #[serde(skip_serializing_if = "empty")]
    pub model: String,
    pub mode: Mode,
    /// "auto", "claude", "codex", "gemini", "pi" or "generic".
    #[serde(skip_serializing_if = "empty")]
    pub tool_profile: String,
    #[serde(skip_serializing_if = "empty")]
    pub cols: u16,
    #[serde(skip_serializing_if = "empty")]
    pub rows: u16,
    pub cwd: String,
    pub os: String,
    pub shell: String,
    #[serde(skip_serializing_if = "empty")]
    pub resume_id: String,
    #[serde(skip_serializing_if = "empty")]
    pub steal: bool,
    #[serde(skip_serializing_if = "empty")]
    pub last_server_seq: u64,
    #[serde(skip_serializing_if = "empty")]
    pub env_meta: BTreeMap<String, String>,
    /// A session of the same user that this new one takes over from.
    #[serde(skip_serializing_if = "empty")]
    pub replaces: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub transcripts: Option<TranscriptHello>,
}

/// Acknowledges a session start or reconnect.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct WelcomePayload {
    pub session_id: String,
    pub agent: String,
    pub mode: Mode,
    #[serde(skip_serializing_if = "empty")]
    pub shadow_cwd: String,
    #[serde(skip_serializing_if = "empty")]
    pub resumed: bool,
    /// Frames the client asked for (seq > `last_server_seq`) are gone: its
    /// screen is stale.
    #[serde(skip_serializing_if = "empty")]
    pub gap: bool,
    #[serde(skip_serializing_if = "empty")]
    pub last_client_seq: u64,
    /// The agent is gone: the rest of its output follows, and nothing the
    /// client sends reaches it.
    #[serde(skip_serializing_if = "empty")]
    pub ended: bool,
    /// The turn was cancelled because the client was away too long.
    #[serde(skip_serializing_if = "empty")]
    pub cancelled: bool,
    /// After how many milliseconds without a client that happens.
    #[serde(skip_serializing_if = "empty")]
    pub offline_cancel_ms: i64,
    #[serde(skip_serializing_if = "empty")]
    pub capabilities: Vec<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub transcripts: Option<TranscriptWelcome>,
}

/// Token and cost counts for the client's status line.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct UsagePayload {
    #[serde(skip_serializing_if = "empty")]
    pub input_tokens: i64,
    #[serde(skip_serializing_if = "empty")]
    pub output_tokens: i64,
    #[serde(skip_serializing_if = "empty")]
    pub cache_read: i64,
    #[serde(skip_serializing_if = "empty")]
    pub cache_create: i64,
    #[serde(skip_serializing_if = "empty")]
    pub cost_usd: f64,
    #[serde(skip_serializing_if = "empty")]
    pub account_switched: bool,
}

/// A failure the server reports. Codes in use: `auth`, `bad_request`, `busy`,
/// `gone`, `internal`, `sandbox`, `terminated`.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct ErrorPayload {
    pub code: String,
    pub message: String,
}

/// The end of a session.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct ClosePayload {
    /// The agent's exit code; absent when the client closes.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub exit_code: Option<i64>,
    pub reason: String,
}
