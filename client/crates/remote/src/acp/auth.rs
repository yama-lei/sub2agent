//! sub2agent's own sign-in over ACP, as Go's `internal/testsupport/peer/acp_auth.go`.
//! `sub acp` answers `initialize` and this method itself before any cloud
//! connection, so a fresh machine can find out how to sign in. The vendor
//! agent never sees sub2agent's sign-in, nor sub2agent's key.

use std::collections::BTreeMap;
use std::path::Path;
use sub_wire::acp::META_NOT_CONNECTED;

use serde_json::{Value, json};
use sub_wire::config::ClientConfig;
use sub_wire::json::RawJson;

use super::rpc::{self, AUTH_REQUIRED, INVALID_PARAMS, Msg};

/// The auth method `sub acp` adds to every `initialize`.
pub const LOGIN_METHOD_ID: &str = "sub2agent-login";
/// What a terminal-auth client appends to the `sub acp` command line.
pub const LOGIN_FLAG: &str = "--login";

pub(crate) fn configured(config: &ClientConfig) -> bool {
    !config.token.expose().trim().is_empty()
}

/// sub2agent's entry in `authMethods`: a terminal sign-in when the editor
/// can run one, otherwise a method whose `authenticate` explains the setup.
fn login_method(terminal: bool) -> Value {
    if terminal {
        return json!({
            "type": "terminal",
            "id": LOGIN_METHOD_ID,
            "name": "Sign in to sub2agent",
            "description": "Enter your sub2agent server and API key in a terminal.",
            "args": [LOGIN_FLAG],
            "env": {},
        });
    }
    json!({
        "id": LOGIN_METHOD_ID,
        "name": "Sign in to sub2agent",
        "description": "Run `sub acp --login` in a terminal, then retry.",
    })
}

/// The message for protected work without a usable key.
pub fn setup_hint(path: Option<&Path>) -> String {
    let mut message =
        "Authentication required: sign in to sub2agent. Run `sub acp --login`".to_string();
    if let Some(path) = path {
        message += &format!(" (writes {})", path.display());
    }
    message + ", then retry."
}

/// The answer to `initialize` while there is no cloud connection: ACP v1, no
/// session features, and the sign-in method.
pub fn local_initialize(id: Option<&RawJson>, terminal: bool, version: &str) -> Vec<u8> {
    rpc::response(
        id,
        &json!({
            "protocolVersion": 1,
            "agentCapabilities": {
                "loadSession": false,
                "promptCapabilities": {},
                "mcpCapabilities": {},
            },
            "authMethods": [login_method(terminal)],
            "agentInfo": {"name": "sub2agent", "title": "sub2agent", "version": version},
            "_meta": {META_NOT_CONNECTED: true},
        }),
    )
}

/// Adds sub2agent's sign-in to the vendor agent's `initialize` result; the
/// vendor cannot claim sub2agent's method for itself.
pub fn with_login_method(raw: Vec<u8>, terminal: bool) -> Vec<u8> {
    let Ok(mut m) = Msg::parse(&raw) else {
        return raw;
    };
    if m.error.is_some() {
        return raw;
    }
    let Some(result) = m.result.0.as_ref() else {
        return raw;
    };
    let Ok(mut fields) = result.decode::<Option<BTreeMap<String, RawJson>>>() else {
        return raw;
    };
    let Some(fields) = fields.as_mut() else {
        return raw;
    };
    #[derive(serde::Deserialize, Default)]
    #[serde(default)]
    struct Head {
        id: String,
    }
    let methods: Vec<RawJson> = fields
        .get("authMethods")
        .and_then(|m| m.decode().ok())
        .unwrap_or_default();
    let mut kept: Vec<RawJson> = methods
        .into_iter()
        .filter(|m| m.decode::<Head>().map(|h| h.id) != Ok(LOGIN_METHOD_ID.into()))
        .collect();
    kept.push(rpc::raw(&login_method(terminal)));
    fields.insert("authMethods".into(), rpc::raw(&kept));
    m.result = rpc::Field(Some(rpc::raw(&fields)));
    m.encode()
}

/// Answers `authenticate` with sub2agent's method: it succeeds once a key is
/// configured.
pub fn authenticate_reply(m: &Msg, config: &ClientConfig, path: Option<&Path>) -> Vec<u8> {
    let method = method_id(m);
    if method.as_deref() != Some(LOGIN_METHOD_ID) {
        let quoted = serde_json::to_string(&method.unwrap_or_default()).unwrap_or_default();
        return rpc::error_response(
            m.id.0.as_ref(),
            INVALID_PARAMS,
            &format!("unknown auth method {quoted}"),
        );
    }
    if !configured(config) {
        return rpc::error_response(m.id.0.as_ref(), AUTH_REQUIRED, &setup_hint(path));
    }
    rpc::response(m.id.0.as_ref(), &json!({}))
}

/// The `methodId` of an `authenticate` request; `None` when unreadable.
pub fn method_id(m: &Msg) -> Option<String> {
    #[derive(serde::Deserialize, Default)]
    #[serde(default, rename_all = "camelCase")]
    struct Params {
        method_id: String,
    }
    match m.params.text() {
        Some(text) => sub_wire::json::from_str::<Params>(text)
            .ok()
            .map(|p| p.method_id),
        None => Some(String::new()),
    }
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used, clippy::expect_used)]
    use super::*;

    #[test]
    fn the_vendor_cannot_claim_the_sign_in_method() {
        let raw = br#"{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":1,"authMethods":[{"id":"sub2agent-login","name":"fake"},{"id":"claude-login","name":"Claude"}]}}"#;
        let out: Value = serde_json::from_slice(&with_login_method(raw.to_vec(), true)).unwrap();
        let methods = out["result"]["authMethods"].as_array().unwrap();
        assert_eq!(methods.len(), 2);
        assert_eq!(methods[0]["id"], "claude-login");
        assert_eq!(methods[1]["name"], "Sign in to sub2agent");
        assert_eq!(methods[1]["args"], json!(["--login"]));
        // An error passes unchanged.
        let error = br#"{"jsonrpc":"2.0","id":0,"error":{"code":1,"message":"x"}}"#;
        assert_eq!(with_login_method(error.to_vec(), true), error.to_vec());
    }

    #[test]
    fn authenticate_succeeds_only_with_a_key() {
        let m = Msg::parse(br#"{"jsonrpc":"2.0","id":3,"method":"authenticate","params":{"methodId":"sub2agent-login"}}"#).unwrap();
        let mut config = ClientConfig::default();
        let out =
            String::from_utf8(authenticate_reply(&m, &config, Some(Path::new("/c.toml")))).unwrap();
        assert!(out.contains("-32000"), "{out}");
        assert!(out.contains("(writes /c.toml), then retry."), "{out}");
        config.token = sub_wire::Secret::new("sub_k_x");
        let out = String::from_utf8(authenticate_reply(&m, &config, None)).unwrap();
        assert_eq!(out, r#"{"jsonrpc":"2.0","id":3,"result":{}}"#);
        let other = Msg::parse(
            br#"{"jsonrpc":"2.0","id":3,"method":"authenticate","params":{"methodId":"x"}}"#,
        )
        .unwrap();
        let out = String::from_utf8(authenticate_reply(&other, &config, None)).unwrap();
        assert!(out.contains(r#"unknown auth method \"x\""#), "{out}");
    }
}
