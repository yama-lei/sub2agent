//! Transcript mirroring, resume and archive upload, in a session and for
//! `sub sync`.

use serde::{Deserialize, Serialize};

use super::{empty, string_enum};
use crate::secret::{Base64, Secret};

pub const TRANSCRIPTS_PLAN_PATH: &str = "/v1/transcripts/plan";
pub const TRANSCRIPTS_APPEND_PATH: &str = "/v1/transcripts/append";

/// How to write transcripts in the client's form and, with a key, which of
/// the project's sessions the client holds.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct TranscriptHello {
    /// The base64 KEK from `sub login`; empty: no cloud sync.
    #[serde(skip_serializing_if = "Secret::is_empty")]
    pub key: Secret,
    #[serde(skip_serializing_if = "empty")]
    pub project: String,
    #[serde(skip_serializing_if = "empty")]
    pub home: String,
    #[serde(skip_serializing_if = "empty")]
    pub rewrite_tool_names: bool,
    /// The project's local transcripts, most recent first.
    #[serde(skip_serializing_if = "empty")]
    pub files: Vec<TranscriptFile>,
    /// The client uploads the session `hello.resume_id` names even when the
    /// server opens no archive.
    #[serde(skip_serializing_if = "empty")]
    pub resume_local: bool,
}

/// One local transcript: a session's file, or one nested under it.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct TranscriptFile {
    pub session_id: String,
    #[serde(skip_serializing_if = "empty")]
    pub subpath: String,
    pub size: i64,
    /// Unix seconds.
    pub mtime: i64,
}

string_enum! {
    /// Transcript sync status in a welcome.
    TranscriptStatus {
        On = "on",
        /// No key, or the server keeps no archive.
        Off = "off",
        /// The password changed: run `sub login`.
        KeyStale = "key_stale",
    }
}

/// Answers [`TranscriptHello`].
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct TranscriptWelcome {
    pub status: TranscriptStatus,
    /// Files the server wants before the session runs.
    #[serde(skip_serializing_if = "empty")]
    pub need: Vec<TranscriptNeed>,
    /// Files to upload in the background once it runs.
    #[serde(skip_serializing_if = "empty")]
    pub later: Vec<TranscriptNeed>,
    /// The server takes gzipped `transcript_upload` data.
    #[serde(skip_serializing_if = "empty")]
    pub gzip: bool,
}

/// Asks for a local file from `offset` on. `prefix_sha256` is the hex SHA-256
/// of the server's first `offset` bytes, which the client's must match.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct TranscriptNeed {
    pub session_id: String,
    #[serde(skip_serializing_if = "empty")]
    pub subpath: String,
    pub offset: i64,
    #[serde(skip_serializing_if = "empty")]
    pub prefix_sha256: String,
}

/// Transcript lines from the server, in the client's form: the bytes
/// `lines.join("\n") + "\n"`, to append where the client's file is exactly
/// `offset` bytes long and, when set, its SHA-256 is `prefix_sha256`.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct TranscriptSyncPayload {
    pub agent: String,
    pub session_id: String,
    #[serde(skip_serializing_if = "empty")]
    pub subpath: String,
    pub offset: i64,
    #[serde(skip_serializing_if = "empty")]
    pub prefix_sha256: String,
    pub lines: Vec<String>,
}

/// Part of a local transcript the server asked for. The last frame of a file
/// sets `last`, with the whole file's SHA-256, or `skip` when the client's
/// file does not continue the server's.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct TranscriptUploadPayload {
    pub agent: String,
    pub session_id: String,
    #[serde(skip_serializing_if = "empty")]
    pub subpath: String,
    pub offset: i64,
    #[serde(skip_serializing_if = "Base64::is_empty")]
    pub data_b64: Base64,
    /// "gzip" when `data_b64` is this chunk gzipped, allowed only when the
    /// welcome set `gzip`. Offsets and hashes count uncompressed bytes.
    #[serde(skip_serializing_if = "empty")]
    pub encoding: String,
    #[serde(rename = "final", skip_serializing_if = "empty")]
    pub last: bool,
    #[serde(skip_serializing_if = "empty")]
    pub sha256: String,
    #[serde(skip_serializing_if = "empty")]
    pub skip: bool,
}

/// `sub sync`: lists local files; the answer names those the archive has less
/// of.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct TranscriptsPlanRequest {
    pub key: Secret,
    pub agent: String,
    pub project: String,
    pub files: Vec<TranscriptFile>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct TranscriptsPlanResponse {
    pub status: TranscriptStatus,
    #[serde(skip_serializing_if = "empty")]
    pub need: Vec<TranscriptNeed>,
}

/// Adds lines to an archived file that is exactly `offset` bytes long. Only
/// whole lines are kept: the next request starts at the answer's offset.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct TranscriptsAppendRequest {
    pub key: Secret,
    pub agent: String,
    pub project: String,
    pub session_id: String,
    #[serde(skip_serializing_if = "empty")]
    pub subpath: String,
    pub offset: i64,
    /// "" or "gzip".
    #[serde(skip_serializing_if = "empty")]
    pub encoding: String,
    pub data_b64: Base64,
}

/// The archived file's size after the append.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct TranscriptsAppendResponse {
    pub offset: i64,
}
