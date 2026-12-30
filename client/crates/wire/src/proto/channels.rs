//! The terminal, ACP, reverse-MCP, clipboard and file channels.

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};
use serde_json::Value;

use super::empty;
use crate::json::RawJson;
use crate::secret::Base64;

/// Terminal bytes: `pty_in` and `pty_out`.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct PtyDataPayload {
    pub data_b64: Base64,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct PtyResizePayload {
    pub cols: u16,
    pub rows: u16,
}

/// One ACP JSON-RPC message.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct AcpMsgPayload {
    pub jsonrpc_raw: RawJson,
}

/// An MCP tool descriptor.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct McpToolDef {
    pub name: String,
    #[serde(skip_serializing_if = "empty")]
    pub description: String,
    #[serde(rename = "inputSchema")]
    pub input_schema: RawJson,
    #[serde(skip_serializing_if = "empty")]
    pub annotations: BTreeMap<String, Value>,
}

/// The tools the client offers to the remote agent.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct McpToolsSyncPayload {
    pub tools: Vec<McpToolDef>,
}

/// The remote agent calls a local tool.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct McpCallPayload {
    pub call_id: String,
    pub name: String,
    pub arguments: RawJson,
    /// The external agent that asks, on a machine's connection only.
    #[serde(skip_serializing_if = "empty")]
    pub from: String,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct McpResultPayload {
    pub call_id: String,
    pub content: RawJson,
    #[serde(skip_serializing_if = "empty")]
    pub is_error: bool,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct McpCancelPayload {
    pub call_id: String,
}

/// The remote agent asks for the local clipboard.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct ClipReqPayload {
    pub mime_types: Vec<String>,
    pub req_id: String,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct ClipRespPayload {
    pub data_b64: Base64,
    pub empty: bool,
    pub mime_type: String,
    pub req_id: String,
}

/// A local file for the remote agent to read.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct FileStagePayload {
    pub data_b64: Base64,
    pub filename: String,
    pub req_id: String,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct FileStagedPayload {
    pub remote_path: String,
    pub req_id: String,
}

/// Offers one folder of this machine to the agents the user connected over
/// the server's public MCP endpoint. `level` is `read`, `write` or `shell`.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct MachineHelloPayload {
    pub machine_id: String,
    pub name: String,
    pub os: String,
    pub folder: String,
    pub level: String,
    pub version: String,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct MachineReadyPayload {
    pub id: String,
}
