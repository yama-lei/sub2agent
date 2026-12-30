//! JSON-RPC 2.0 messages read with the rules of Go's `internal/acp`, so both
//! clients take the same message for a request, a notification or a reply.

use std::collections::BTreeMap;

use serde::de::Deserializer;
use serde::{Deserialize, Serialize};
use sub_wire::json::{self, RawJson};

/// Fits one 20 MiB attachment after base64, leaving room in the gateway's
/// 32 MiB WebSocket frame for the envelope.
pub const MAX_MESSAGE_BYTES: usize = 30 << 20;

pub const INVALID_REQUEST: i64 = -32600;
pub const METHOD_NOT_FOUND: i64 = -32601;
pub const INVALID_PARAMS: i64 = -32602;
pub const INTERNAL: i64 = -32603;
/// ACP's "authentication required".
pub const AUTH_REQUIRED: i64 = -32000;

/// A member that may be absent; `null` counts as present, as with Go's
/// `json.RawMessage`.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Field(pub Option<RawJson>);

impl<'de> Deserialize<'de> for Field {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        RawJson::deserialize(deserializer).map(|raw| Field(Some(raw)))
    }
}

impl Serialize for Field {
    fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        match &self.0 {
            Some(raw) => raw.serialize(serializer),
            None => serializer.serialize_unit(),
        }
    }
}

impl Field {
    fn is_absent(&self) -> bool {
        self.0.is_none()
    }

    pub fn text(&self) -> Option<&str> {
        self.0.as_ref().map(RawJson::as_str)
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct RpcError {
    #[serde(default)]
    pub code: i64,
    #[serde(default)]
    pub message: String,
    #[serde(default, skip_serializing_if = "Field::is_absent")]
    pub data: Field,
}

/// One message: a request has an id and a method, a notification a method
/// only, a reply an id and a result or an error.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Msg {
    #[serde(default)]
    pub jsonrpc: String,
    #[serde(default, skip_serializing_if = "Field::is_absent")]
    pub id: Field,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub method: String,
    #[serde(default, skip_serializing_if = "Field::is_absent")]
    pub params: Field,
    #[serde(default, skip_serializing_if = "Field::is_absent")]
    pub result: Field,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub error: Option<RpcError>,
}

impl Msg {
    /// Reads one message and checks what it is.
    pub fn parse(raw: &[u8]) -> Result<Msg, String> {
        if raw.len() > MAX_MESSAGE_BYTES {
            return Err(format!(
                "message of {} bytes exceeds {MAX_MESSAGE_BYTES}",
                raw.len()
            ));
        }
        let m: Msg = json::from_slice(raw).map_err(|e| e.to_string())?;
        if m.jsonrpc != "2.0" {
            return Err("not JSON-RPC 2.0".into());
        }
        if let Some(id) = m.id.text()
            && !valid_id(id)
        {
            return Err("id must be a string or a number".into());
        }
        if m.method.is_empty() && m.id.is_absent() {
            return Err("message has neither method nor id".into());
        }
        Ok(m)
    }

    pub fn is_request(&self) -> bool {
        !self.method.is_empty() && !self.id.is_absent()
    }

    pub fn is_notification(&self) -> bool {
        !self.method.is_empty() && self.id.is_absent()
    }

    pub fn is_response(&self) -> bool {
        self.method.is_empty() && !self.id.is_absent()
    }

    /// The id as a map key, as Go's `IDKey`.
    pub fn id_key(&self) -> String {
        id_key(self.id.text().unwrap_or(""))
    }

    pub fn encode(&self) -> Vec<u8> {
        match json::to_string(self) {
            Ok(text) => text.into_bytes(),
            Err(e) => error_response(None, INTERNAL, &format!("encode: {e}")),
        }
    }
}

fn valid_id(id: &str) -> bool {
    match id.trim().as_bytes().first() {
        Some(b'"') => json::from_str::<String>(id).is_ok(),
        Some(b'-' | b'0'..=b'9') => true,
        _ => false,
    }
}

/// `s:` and the text of a string id, or `n:` and a number id as written.
pub fn id_key(id: &str) -> String {
    let id = id.trim();
    if id.starts_with('"') {
        return format!("s:{}", json::from_str::<String>(id).unwrap_or_default());
    }
    format!("n:{id}")
}

/// The error reply to a request; no id is `null`.
pub fn error_response(id: Option<&RawJson>, code: i64, message: &str) -> Vec<u8> {
    error_with(id, code, message, Field::default())
}

/// Like `error_response`, with a `data.reason` the Local Host acts on.
pub fn error_reason(id: Option<&RawJson>, code: i64, message: &str, reason: &str) -> Vec<u8> {
    let data = RawJson::of(&serde_json::json!({ "reason": reason })).ok();
    error_with(id, code, message, Field(data))
}

fn error_with(id: Option<&RawJson>, code: i64, message: &str, data: Field) -> Vec<u8> {
    let id = id.cloned().or_else(|| RawJson::parse("null").ok());
    Msg {
        jsonrpc: "2.0".into(),
        id: Field(id),
        method: String::new(),
        params: Field::default(),
        result: Field::default(),
        error: Some(RpcError {
            code,
            message: message.into(),
            data,
        }),
    }
    .encode_plain()
}

/// The result reply to a request.
pub fn response<T: Serialize>(id: Option<&RawJson>, result: &T) -> Vec<u8> {
    match RawJson::of(result) {
        Ok(result) => Msg {
            jsonrpc: "2.0".into(),
            id: Field(id.cloned()),
            method: String::new(),
            params: Field::default(),
            result: Field(Some(result)),
            error: None,
        }
        .encode(),
        Err(e) => error_response(id, INTERNAL, &e.to_string()),
    }
}

/// A request with `id`.
pub fn request(id: RawJson, method: &str, params: Option<RawJson>) -> Vec<u8> {
    Msg {
        jsonrpc: "2.0".into(),
        id: Field(Some(id)),
        method: method.into(),
        // Go writes a request's unset params as null.
        params: Field(params.or_else(|| RawJson::parse("null").ok())),
        result: Field::default(),
        error: None,
    }
    .encode()
}

impl Msg {
    /// Writing an error reply cannot fail; this one never recurses.
    fn encode_plain(&self) -> Vec<u8> {
        json::to_string(self)
            .map(String::into_bytes)
            .unwrap_or_else(|_| {
                br#"{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"encode"}}"#
                    .to_vec()
            })
    }
}

/// Params as an object; none or `null` is an empty one.
pub fn object(params: &Field) -> Result<BTreeMap<String, RawJson>, String> {
    match params.text().map(str::trim) {
        None | Some("") | Some("null") => Ok(BTreeMap::new()),
        Some(text) => json::from_str(text).map_err(|_| "params must be an object".to_string()),
    }
}

/// The JSON text of `value`, or `null`.
pub fn raw<T: Serialize + ?Sized>(value: &T) -> RawJson {
    RawJson::of(value)
        .or_else(|_| RawJson::parse("null"))
        .unwrap_or_default()
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used, clippy::expect_used)]
    use super::*;

    #[test]
    fn messages_are_told_apart_as_in_go() {
        let request = Msg::parse(br#"{"jsonrpc":"2.0","id":1,"method":"m"}"#).unwrap();
        assert!(request.is_request());
        let note = Msg::parse(br#"{"jsonrpc":"2.0","method":"m"}"#).unwrap();
        assert!(note.is_notification());
        let reply = Msg::parse(br#"{"jsonrpc":"2.0","id":"a","result":null}"#).unwrap();
        assert!(reply.is_response());
        assert_eq!(reply.id_key(), "s:a");
        // Go's json.RawMessage keeps a null id, which is not a valid one.
        assert!(Msg::parse(br#"{"jsonrpc":"2.0","id":null,"method":"m"}"#).is_err());
        assert!(Msg::parse(br#"{"jsonrpc":"2.0","id":{},"method":"m"}"#).is_err());
        assert!(Msg::parse(br#"{"jsonrpc":"1.0","id":1,"method":"m"}"#).is_err());
        assert!(Msg::parse(br#"{"jsonrpc":"2.0"}"#).is_err());
        // Names match without case, the last one winning, as in Go.
        let m = Msg::parse(br#"{"jsonrpc":"2.0","method":"a","METHOD":"fs/x"}"#).unwrap();
        assert_eq!(m.method, "fs/x");
    }

    #[test]
    fn twenty_mib_attachment_fits_acp() {
        let mut raw = br#"{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"image","mimeType":"image/png","data":""#.to_vec();
        let encoded = (20usize << 20).div_ceil(3) * 4;
        raw.resize(raw.len() + encoded - 1, b'A');
        raw.extend_from_slice(br#"="}]}}"#);
        assert!(Msg::parse(&raw).unwrap().is_request());
        raw.resize(MAX_MESSAGE_BYTES + 1, b' ');
        assert!(Msg::parse(&raw).unwrap_err().contains("exceeds"));
    }

    #[test]
    fn an_error_reply_carries_the_request_id() {
        let id = RawJson::parse("7").unwrap();
        let text = String::from_utf8(error_response(Some(&id), METHOD_NOT_FOUND, "no")).unwrap();
        assert_eq!(
            text,
            r#"{"jsonrpc":"2.0","id":7,"error":{"code":-32601,"message":"no"}}"#
        );
        let text = String::from_utf8(error_response(None, INTERNAL, "x")).unwrap();
        assert!(text.contains(r#""id":null"#), "{text}");
    }
}
