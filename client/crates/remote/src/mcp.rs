//! Stateless MCP tools for the authenticated gateway's ACP hop (spec §13.13).
//! The registration, gate, execution and cancellation live together: for one
//! socket, or as long as the worker can come back to its agent (§13.16). The ordinary ACP editor/agent stream never enters this handler.

use std::collections::{HashMap, VecDeque};
use std::sync::{Arc, OnceLock};
use std::time::Duration;

use serde::Deserialize;
use serde_json::{Value, json, value::RawValue};
use sub_gate::{Cancel, ToolCall};
use sub_wire::crypto::random_hex;
use sub_wire::json::RawJson;
use sub_wire::proto::{FrameType, Mode, VERSION, WelcomePayload};
use tokio::task::JoinSet;

use crate::Error;
use crate::link::{Link, Reader, frame};
use crate::outbox::Outbox;
use crate::tools::Tools;

pub const LANE: &str = "com.subagent/mcp";
pub const REVISION: &str = "2026-07-28";
const CAPABILITY: &str = "mcp_over_acp_2026-07-28";
const MAX_ACTIVE: usize = 16;
// Account for arguments and potential outputs until the reply is written.
// Read can return a 20 MiB image encoded as base64.
const MAX_RETAINED: usize = 96 << 20;
const RECENT: usize = 128;
const WAIT: Duration = Duration::from_secs(10);

pub fn negotiated(w: &WelcomePayload, agent: &str, acp: bool) -> Result<bool, Error> {
    let mut offers = w
        .capabilities
        .iter()
        .filter(|s| s.starts_with("mcp_over_acp_"));
    let Some(offer) = offers.next() else {
        return Ok(false);
    };
    if !acp
        || w.mode != Mode::Acp
        || w.agent != agent
        || w.resumed
        || offer != CAPABILITY
        || offers.next().is_some()
        || w.capabilities.iter().any(|s| s == "reverse_mcp")
    {
        return Err(Error::Broken("invalid MCP-over-ACP negotiation".into()));
    }
    Ok(true)
}

// The gateway and provider agree on this reserved route. The gateway alone
// assigns outer integer ids; logical request ids are strings as in the RFD.
// Parse strictly here, without the legacy wire decoder's field aliases.
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Packet {
    v: i64,
    #[serde(rename = "type")]
    kind: String,
    id: String,
    #[serde(default)]
    seq: u64,
    #[serde(rename = "ack")]
    _ack: Option<u64>,
    payload: Payload,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Payload {
    jsonrpc_raw: Rpc,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Rpc {
    jsonrpc: String,
    id: Option<u64>,
    method: String,
    // Parse separately so duplicate fields are never collapsed by a Value.
    params: Box<RawValue>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct Cancellation {
    request_id: u64,
}

fn message(bytes: &[u8], seq: u64) -> Result<Rpc, &'static str> {
    let invalid = "invalid ACP tool message";
    if bytes.len() > 17 << 20 {
        return Err("oversized ACP tool request");
    }
    let packet: Packet = serde_json::from_slice(bytes).map_err(|_| invalid)?;
    if packet.v != VERSION
        || packet.kind != "acp_msg"
        || packet.id != LANE
        || packet.seq != seq
        || packet.payload.jsonrpc_raw.jsonrpc != "2.0"
    {
        return Err(invalid);
    }
    Ok(packet.payload.jsonrpc_raw)
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct Request {
    server_id: String,
    request_id: String,
    method: String,
    params: Option<Box<RawValue>>,
    // The private stdio shim does not know native ACP attribution. Reject
    // any such claim. Only the original WSS workspace may supply a gate.
    session_id: Option<String>,
    tool_call_id: Option<String>,
    #[serde(rename = "_meta")]
    _meta: Option<serde_json::Map<String, Value>>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Params {
    #[serde(rename = "_meta")]
    meta: Meta,
    name: Option<String>,
    #[serde(default)]
    arguments: Option<serde_json::Map<String, Value>>,
}

// Additional metadata is opaque. It never supplies session identity or policy.
#[derive(Deserialize)]
struct Meta {
    #[serde(rename = "io.modelcontextprotocol/protocolVersion")]
    version: String,
    #[serde(rename = "io.modelcontextprotocol/clientCapabilities")]
    _capabilities: serde_json::Map<String, Value>,
}

struct Operation {
    request_id: String,
    method: String,
    params: Params,
}

fn binding(id: u64, code: i32, message: &str) -> Value {
    json!({"jsonrpc":"2.0","id":id,"error":{"code":code,"message":message}})
}

fn inner_error(id: u64, code: i32, message: &str) -> Value {
    json!({"jsonrpc":"2.0","id":id,"result":{"error":{"code":code,"message":message}}})
}

fn answer(id: u64, result: Value) -> Value {
    json!({"jsonrpc":"2.0","id":id,"result":{"result":result}})
}

fn request(id: u64, rpc: Rpc, server: &str) -> Result<Operation, Value> {
    let invalid = || binding(id, -32602, "Invalid ACP tool request");
    if rpc.method != "mcp/message" {
        return Err(binding(id, -32601, "Unknown provider request"));
    }
    let req: Request = serde_json::from_str(rpc.params.get()).map_err(|_| invalid())?;
    if req.server_id != server {
        return Err(binding(id, -32002, "Unknown provider registration"));
    }
    if req.request_id.is_empty()
        || req.request_id.len() > 256
        || req.session_id.is_some()
        || req.tool_call_id.is_some()
    {
        return Err(invalid());
    }
    let params = req.params.as_deref().map_or("null", RawValue::get);
    if params != "null" && !params.starts_with('{') {
        return Err(invalid());
    }
    let params: Params = serde_json::from_str(params)
        .map_err(|_| inner_error(id, -32602, "Invalid MCP parameters or metadata"))?;
    if params.meta.version != REVISION {
        let mut error = inner_error(id, -32022, "Unsupported protocol version");
        error["result"]["error"]["data"] =
            json!({"requested":params.meta.version,"supported":[REVISION]});
        return Err(error);
    }
    Ok(Operation {
        request_id: req.request_id,
        method: req.method,
        params,
    })
}

fn response(value: Value) -> String {
    json!({"v":VERSION,"type":"acp_msg","id":LANE,"payload":{"jsonrpc_raw":value}}).to_string()
}

/// Where answers go.
#[derive(Clone)]
pub enum Replies {
    /// To this connection only.
    Link(Arc<Link>),
    /// Over as many as it takes.
    Outbox(Arc<Outbox>),
}

impl Replies {
    async fn send(&self, value: Value, of_tool: bool) -> Result<(), &'static str> {
        let link = match self {
            Replies::Outbox(outbox) => {
                let raw = RawJson::of(&value).map_err(|_| "ACP tool response lost")?;
                outbox.post_result(raw);
                return Ok(());
            }
            Replies::Link(link) => link,
        };
        let sending = async {
            match of_tool {
                true => link.send_reply(response(value)).await,
                false => link.send(response(value)).await,
            }
        };
        tokio::time::timeout(WAIT, sending)
            .await
            .map_err(|_| "ACP tool response timed out")?
            .map_err(|_| "ACP tool response lost")
    }
}

struct Active {
    logical: String,
    stop: Cancel,
    /// Why the worker itself stopped the tool.
    why: Arc<OnceLock<&'static str>>,
    reserved: usize,
}

pub struct Provider {
    server: String,
    active: HashMap<u64, Active>,
    // Reject recently seen application IDs as well as duplicate wire seq.
    completed: VecDeque<(u64, String)>,
    tasks: JoinSet<u64>,
}

impl Provider {
    /// An explicit round trip before the client sends editor messages or
    /// uploads. Discovery cannot start work or register a different server.
    pub async fn register(link: &Link, reader: &mut Reader, tools: &Tools) -> Result<Self, Error> {
        let server = random_hex::<16>().map_err(|e| Error::Setup(e.to_string()))?;
        let declaration = json!({"mcpServers":[{"type":"acp","name":"remote","serverId":server}]});
        let failed = || Error::Broken("MCP-over-ACP registration failed".into());
        let exchange = async {
            link.send(frame(FrameType::McpToolsSync, "", &declaration)?)
                .await
                .map_err(|_| failed())?;
            let bytes = reader.next_within(WAIT).await.map_err(|_| failed())?;
            let msg = message(&bytes, 0).map_err(|_| failed())?;
            let id = msg.id.ok_or_else(failed)?;
            let req = match request(id, msg, &server) {
                Ok(req) if req.method == "tools/list" => req,
                other => {
                    let error = other
                        .err()
                        .unwrap_or_else(|| binding(id, -32602, "Expected tool discovery"));
                    let _ = link.send(response(error)).await;
                    return Err(failed());
                }
            };
            link.send(response(answer(id, tools.list())))
                .await
                .map_err(|_| failed())?;
            Ok((id, req.request_id))
        };
        let first = tokio::time::timeout(WAIT, exchange)
            .await
            .map_err(|_| failed())??;
        Ok(Self {
            server,
            active: HashMap::new(),
            completed: VecDeque::from([first]),
            tasks: JoinSet::new(),
        })
    }

    pub async fn receive(
        &mut self,
        bytes: &[u8],
        seq: u64,
        replies: &Replies,
        tools: &Arc<Tools>,
    ) -> Result<(), &'static str> {
        if seq == 0 {
            return Err("unsequenced ACP tool request");
        }
        let rpc = message(bytes, seq)?;
        let Some(id) = rpc.id else {
            if rpc.method == "$/cancel_request"
                && let Ok(cancel) = serde_json::from_str::<Cancellation>(rpc.params.get())
                && let Some(active) = self.active.get(&cancel.request_id)
            {
                active.stop.cancel();
            }
            return Ok(());
        };
        while let Some(done) = self.tasks.try_join_next() {
            let outer = done.map_err(|_| "ACP worker failed")?;
            if let Some(active) = self.active.remove(&outer) {
                self.completed.push_back((outer, active.logical));
                if self.completed.len() > RECENT {
                    self.completed.pop_front();
                }
            }
        }
        let reply = match request(id, rpc, &self.server) {
            Err(response) => response,
            Ok(req) => match self.dispatch(id, req, bytes.len(), replies, tools) {
                Some(response) => response,
                None => return Ok(()),
            },
        };
        replies.send(reply, false).await
    }

    fn dispatch(
        &mut self,
        id: u64,
        req: Operation,
        bytes: usize,
        replies: &Replies,
        tools: &Arc<Tools>,
    ) -> Option<Value> {
        let logical = &req.request_id;
        if self.active.contains_key(&id)
            || self.active.values().any(|a| &a.logical == logical)
            || self
                .completed
                .iter()
                .any(|(prior, old)| *prior == id || old == logical)
        {
            return Some(binding(id, -32602, "Duplicate MCP request"));
        }
        match req.method.as_str() {
            "server/discover" => {
                return Some(answer(
                    id,
                    json!({
                        "supportedVersions":[REVISION],
                        "capabilities":{"tools":{}},
                        "serverInfo":{"name":"remote","version":"1"}
                    }),
                ));
            }
            "tools/list" => return Some(answer(id, tools.list())),
            "tools/call" => {}
            _ => return Some(inner_error(id, -32601, "Unknown MCP method")),
        }
        let Some(name) = req.params.name.filter(|name| tools.offers(name)) else {
            return Some(inner_error(id, -32602, "Unknown tool"));
        };
        let args = Value::Object(req.params.arguments.unwrap_or_default());
        let reserved = bytes
            + if matches!(name.as_str(), "Read" | "read_file") {
                28 << 20
            } else {
                256 << 10
            };
        if self.active.len() >= MAX_ACTIVE
            || self.active.values().map(|a| a.reserved).sum::<usize>() + reserved > MAX_RETAINED
        {
            return Some(binding(id, -32004, "Local tool capacity reached"));
        }
        let stop = Cancel::default();
        let why = Arc::new(OnceLock::new());
        self.active.insert(
            id,
            Active {
                logical: req.request_id.clone(),
                stop: stop.clone(),
                why: why.clone(),
                reserved,
            },
        );
        let call = ToolCall {
            call_id: req.request_id,
            name,
            arguments: args,
        };
        let (replies, tools) = (replies.clone(), tools.clone());
        self.tasks.spawn(async move {
            let cancel = stop.clone();
            let done = tokio::task::spawn_blocking(move || tools.execute(call, &cancel)).await;
            let result = match done {
                // The agent did not ask for this, so it must hear why.
                _ if why.get().is_some() => answer(
                    id,
                    json!({
                        "resultType":"complete",
                        "content":[{"type":"text","text":why.get()}],
                        "isError":true
                    }),
                ),
                _ if stop.is_cancelled() => binding(id, -32800, "Operation cancelled"),
                Ok(Some(tool)) => answer(
                    id,
                    json!({
                        "resultType":"complete",
                        "content":tool.content,
                        "isError":tool.is_error
                    }),
                ),
                _ => binding(id, -32603, "Local tool failed"),
            };
            if replies.send(result, true).await.is_err()
                && let Replies::Link(link) = &replies
            {
                // A partial WebSocket write cannot be recovered or replayed.
                link.kill();
            }
            id
        });
        None
    }

    /// Names this registration to the server when the worker comes back.
    pub fn id(&self) -> &str {
        &self.server
    }

    /// Stops the running tools; the agent hears `why`.
    pub fn stop(&self, why: &'static str) {
        for active in self.active.values() {
            // One that is already stopped keeps its reason.
            if !active.stop.is_cancelled() {
                let _ = active.why.set(why);
                active.stop.cancel();
            }
        }
    }

    pub async fn shutdown(&mut self) {
        for active in self.active.values() {
            active.stop.cancel();
        }
        while self.tasks.join_next().await.is_some() {}
    }
}
