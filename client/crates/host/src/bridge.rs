//! What stands between the Host and an agent that needs more than its ACP:
//! codex speaks another protocol, opencode leaves part of itself out.

use serde_json::{Value, json};

use crate::codex::CodexBridge;
use crate::jsonrpc::{Msg, Raw, RpcError, decode, raw};
use crate::opencode::{OpencodeBridge, Request};

/// What one message led to.
#[derive(Default)]
pub struct Out {
    pub agent: Vec<Msg>,
    pub client: Vec<Msg>,
    /// Requests to the HTTP server of opencode; each outcome goes to
    /// [`OpencodeBridge::answered`].
    pub http: Vec<Request>,
    /// That server is up: its events can be followed from now on.
    pub follow: bool,
}

impl Out {
    pub(crate) fn reply(&mut self, id: Raw, result: Value) {
        self.client.push(Msg::answer(id, Ok(raw(&result))));
    }

    pub(crate) fn fail(&mut self, id: Raw, error: RpcError) {
        self.client.push(Msg::answer(id, Err(error)));
    }

    pub(crate) fn update(&mut self, session: &str, update: Value) {
        let params = json!({ "sessionId": session, "update": update });
        self.client
            .push(Msg::notification("session/update", raw(&params)));
    }
}

/// Keeps state only; the runtime delivers what it returns.
pub enum Bridge {
    Codex(CodexBridge),
    Opencode(OpencodeBridge),
}

impl Bridge {
    pub fn from_client(&mut self, msg: Msg) -> Out {
        match self {
            Self::Codex(bridge) => bridge.from_client(msg),
            Self::Opencode(bridge) => bridge.from_client(msg),
        }
    }

    pub fn from_agent(&mut self, line: &[u8]) -> Result<Out, String> {
        match self {
            Self::Codex(bridge) => bridge.from_agent(line),
            Self::Opencode(bridge) => bridge.from_agent(line),
        }
    }

    pub fn answered(&mut self, token: u64, outcome: Result<Value, String>) -> Out {
        match self {
            Self::Codex(_) => Out::default(),
            Self::Opencode(bridge) => bridge.answered(token, outcome),
        }
    }

    pub fn event(&mut self, event: &Value) -> Out {
        match self {
            Self::Codex(_) => Out::default(),
            Self::Opencode(bridge) => bridge.event(event),
        }
    }
}

/// The string at a JSON pointer, or an empty one.
pub(crate) fn text<'a>(value: &'a Value, pointer: &str) -> &'a str {
    value
        .pointer(pointer)
        .and_then(Value::as_str)
        .unwrap_or_default()
}

pub(crate) fn params(msg: &Msg) -> Value {
    decode(msg.params.as_deref()).unwrap_or_default()
}

pub(crate) fn chunk(kind: &str, body: &str) -> Value {
    json!({"sessionUpdate":kind,"content":{"type":"text","text":body}})
}
