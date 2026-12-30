//! A Host may have viewers with different capabilities. Keep full updates
//! and the occasional filtered alternative, so late joins do not reparse
//! the journal under the Host lock.

use std::sync::Arc;

use serde::Deserialize;
use serde_json::{Value, json};
use sub_wire::acp::DisplayCaps;

use crate::jsonrpc::{Msg, Object, Raw, decode, raw};

/// Remove boolean options only for viewers without that capability. An
/// empty array is significant: options from a prior update must go away.
fn strip_boolean(options: &mut Value) -> bool {
    let Some(list) = options.as_array_mut() else {
        return false;
    };
    let before = list.len();
    list.retain(|o| o["type"] != "boolean");
    before != list.len()
}

pub(crate) fn filter_setup(setup: &mut Object, caps: DisplayCaps) {
    if !caps.boolean
        && let Some(options) = setup.get_mut("configOptions")
        && let Some(mut list) = decode::<Value>(Some(options))
        && strip_boolean(&mut list)
    {
        *options = raw(&list);
    }
}

/// A subscriber that lacks boolean support must not change an option
/// it was never offered, including by omitting the type discriminator.
pub(crate) fn sets_boolean(params: Option<&Raw>, setup: &Object) -> bool {
    let params: Value = decode(params.map(|v| &**v)).unwrap_or_default();
    if params["type"] == "boolean" || params["value"].is_boolean() {
        return true;
    }
    let options: Vec<Value> = decode(setup.get("configOptions").map(|v| &**v)).unwrap_or_default();
    options
        .iter()
        .any(|option| option["type"] == "boolean" && option["id"] == params["configId"])
}

/// Every other notification uses a single shared byte buffer.
#[derive(Clone)]
pub(crate) struct Update {
    original: Arc<[u8]>,
    kind: Kind,
}

#[derive(Clone)]
enum Kind {
    All,
    Notice,
    Compaction,
    Boolean(Arc<[u8]>),
}

impl Update {
    pub fn all(original: Arc<[u8]>) -> Self {
        Self {
            original,
            kind: Kind::All,
        }
    }

    /// The update is already parsed for the Host snapshot. Build
    /// alternate lines with the public session id and sanitized metadata.
    pub fn new(message: Msg, update: &Value) -> Self {
        let original = message.encode().into();
        let kind = match update["sessionUpdate"].as_str() {
            Some("notice") => Kind::Notice,
            Some("compaction_update" | "compaction_summary_chunk") => Kind::Compaction,
            Some("config_option_update") => {
                let mut options = update["configOptions"].clone();
                if !strip_boolean(&mut options) {
                    return Self::all(original);
                }
                let mut params: Value = decode(message.params.as_deref()).unwrap_or_default();
                params["update"]["configOptions"] = options;
                Kind::Boolean(
                    Msg::notification("session/update", raw(&params))
                        .encode()
                        .into(),
                )
            }
            _ => Kind::All,
        };
        Self { original, kind }
    }

    pub fn size(&self) -> usize {
        self.original.len()
            + match &self.kind {
                Kind::Boolean(filtered) => filtered.len(),
                _ => 0,
            }
    }

    /// The whole update, as the agent sent it.
    pub fn line(&self) -> Arc<[u8]> {
        self.original.clone()
    }

    pub fn replayable(&self) -> bool {
        !matches!(self.kind, Kind::Notice)
    }

    pub fn for_viewer(&self, caps: DisplayCaps) -> Option<Arc<[u8]>> {
        match &self.kind {
            Kind::Notice if !caps.notices => None,
            Kind::Compaction if !caps.compaction => None,
            Kind::Boolean(filtered) if !caps.boolean => Some(filtered.clone()),
            _ => Some(self.original.clone()),
        }
    }
}

pub(crate) fn cancel_form() -> Raw {
    raw(&json!({"action":"cancel"}))
}

/// Request-scoped forms and URL challenges require a different routing
/// lifetime. Never reinterpret either as a question for the active session.
pub(crate) fn supported_form(params: &Value) -> bool {
    let schema = &params["requestedSchema"];
    params["mode"] == "form"
        && params.get("requestId").is_none()
        && params["message"].is_string()
        && params.get("url").is_none()
        && params.get("elicitationId").is_none()
        && schema.is_object()
        && schema.get("type").is_none_or(|v| v == "object")
        && schema.get("properties").is_none_or(Value::is_object)
        && schema.get("required").is_none_or(|r| {
            r.is_null()
                || r.as_array().is_some_and(|names| {
                    names.iter().all(|name| {
                        name.as_str()
                            .is_some_and(|name| schema["properties"].get(name).is_some())
                    })
                })
        })
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Answer {
    action: String,
    content: Option<serde_json::Map<String, Value>>,
    #[serde(rename = "_meta")]
    _meta: Option<serde_json::Map<String, Value>>,
}

/// A malformed reply from one terminal must not win the pending question
/// for the others. Only the primitive values requested by the agent count.
pub(crate) fn valid_form_reply(params: &Raw, response: &Raw) -> bool {
    let Some(answer) = decode::<Answer>(Some(response)) else {
        return false;
    };
    match answer.action.as_str() {
        "decline" | "cancel" => return answer.content.is_none(),
        "accept" => {}
        _ => return false,
    }
    let request = decode::<Value>(Some(params)).unwrap_or_default();
    let schema = &request["requestedSchema"];
    let values = answer.content.unwrap_or_default();
    schema["required"]
        .as_array()
        .into_iter()
        .flatten()
        .all(|name| name.as_str().is_some_and(|key| values.contains_key(key)))
        && values
            .iter()
            .all(|(key, value)| valid_field(&schema["properties"][key], value))
}

fn valid_field(field: &Value, value: &Value) -> bool {
    let length = |n: usize, min: &str, max: &str| {
        let n = n as u64;
        field[min].as_u64().is_none_or(|m| n >= m) && field[max].as_u64().is_none_or(|m| n <= m)
    };
    let selected = |choice: &Value, choices: &Value, kind: &str| {
        choice.is_string()
            && choices["enum"]
                .as_array()
                .is_none_or(|all| all.contains(choice))
            && choices[kind]
                .as_array()
                .is_none_or(|all| all.iter().any(|option| option.get("const") == Some(choice)))
    };
    match field["type"].as_str() {
        Some("boolean") => value.is_boolean(),
        Some("integer") => value.as_i64().is_some_and(|n| {
            field["minimum"].as_i64().is_none_or(|m| n >= m)
                && field["maximum"].as_i64().is_none_or(|m| n <= m)
        }),
        Some("number") => value.as_f64().is_some_and(|n| {
            field["minimum"].as_f64().is_none_or(|m| n >= m)
                && field["maximum"].as_f64().is_none_or(|m| n <= m)
        }),
        Some("string") => {
            value
                .as_str()
                .is_some_and(|s| length(s.chars().count(), "minLength", "maxLength"))
                && selected(value, field, "oneOf")
        }
        Some("array") => value.as_array().is_some_and(|items| {
            let allowed = &field["items"];
            length(items.len(), "minItems", "maxItems")
                && (allowed["enum"].is_array() || allowed["anyOf"].is_array())
                && items.iter().all(|item| selected(item, allowed, "anyOf"))
        }),
        _ => false,
    }
}
