use serde::{Deserialize, Deserializer, Serialize};

use super::{VERSION, empty, string_enum};
use crate::json::{self, JsonError, RawJson};

string_enum! {
    /// What an [`Envelope`] carries.
    FrameType {
        Hello = "hello",
        Welcome = "welcome",
        SyncBundle = "sync_bundle",
        Usage = "usage",
        Error = "error",
        Close = "close",
        Ack = "ack",
        PtyIn = "pty_in",
        PtyOut = "pty_out",
        PtyResize = "pty_resize",
        AcpMsg = "acp_msg",
        McpToolsSync = "mcp_tools_sync",
        McpCall = "mcp_call",
        McpResult = "mcp_result",
        McpCancel = "mcp_cancel",
        TranscriptSync = "transcript_sync",
        TranscriptUpload = "transcript_upload",
        ClipReq = "clip_req",
        ClipResp = "clip_resp",
        FileStage = "file_stage",
        FileStaged = "file_staged",
        MachineHello = "machine_hello",
        MachineReady = "machine_ready",
    }
}

/// One JSON frame of the WebSocket stream. Neither side checks `v`.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct Envelope {
    pub v: i64,
    #[serde(rename = "type")]
    pub kind: FrameType,
    #[serde(skip_serializing_if = "empty")]
    pub seq: u64,
    #[serde(skip_serializing_if = "empty")]
    pub ack: u64,
    #[serde(skip_serializing_if = "empty")]
    pub id: String,
    #[serde(skip_serializing_if = "Option::is_none", deserialize_with = "present")]
    pub payload: Option<RawJson>,
}

/// A payload of `null` is a payload.
fn present<'de, D: Deserializer<'de>>(d: D) -> Result<Option<RawJson>, D::Error> {
    RawJson::deserialize(d).map(Some)
}

impl Envelope {
    /// An envelope of this protocol version around `payload`.
    pub fn new<T: Serialize + ?Sized>(
        kind: FrameType,
        seq: u64,
        ack: u64,
        id: impl Into<String>,
        payload: &T,
    ) -> Result<Self, JsonError> {
        Ok(Self {
            v: VERSION,
            kind,
            seq,
            ack,
            id: id.into(),
            payload: Some(RawJson::of(payload)?),
        })
    }

    pub fn from_slice(bytes: &[u8]) -> Result<Self, JsonError> {
        json::from_slice(bytes)
    }

    pub fn to_json(&self) -> Result<String, JsonError> {
        json::to_string(self)
    }
}
