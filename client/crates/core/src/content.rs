//! Conversions from protocol content to what this client can show.

use acp_client::{AcpError, schema as acp};

use crate::ToolContent;

/// Longest error detail shown; agents may attach whole HTTP bodies.
const MAX_DETAIL_CHARS: usize = 2000;
/// How much of the agent's stderr is shown when it exits.
const MAX_STDERR_LINES: usize = 20;

/// The text of one message chunk. Other content is named, not dropped.
pub(crate) fn block_text(block: acp::ContentBlock) -> String {
    match block {
        acp::ContentBlock::Text(text) => text.text,
        other => describe(&other),
    }
}

fn describe(block: &acp::ContentBlock) -> String {
    match block {
        acp::ContentBlock::Text(text) => text.text.clone(),
        acp::ContentBlock::Image(image) => format!("[image: {}]", image.mime_type),
        acp::ContentBlock::Audio(audio) => format!("[audio: {}]", audio.mime_type),
        acp::ContentBlock::ResourceLink(link) => format!("[{}: {}]", link.name, link.uri),
        acp::ContentBlock::Resource(resource) => match &resource.resource {
            acp::EmbeddedResourceResource::TextResourceContents(text) => {
                format!("[file: {}]", text.uri)
            }
            acp::EmbeddedResourceResource::BlobResourceContents(blob) => {
                format!("[file: {}]", blob.uri)
            }
            _ => "[file]".to_string(),
        },
        _ => "[unsupported content]".to_string(),
    }
}

pub(crate) fn tool_content(content: acp::ToolCallContent) -> ToolContent {
    match content {
        acp::ToolCallContent::Content(content) => match content.content {
            acp::ContentBlock::Text(text) => ToolContent::Text(text.text),
            acp::ContentBlock::Resource(resource) => match resource.resource {
                acp::EmbeddedResourceResource::TextResourceContents(text) => {
                    ToolContent::Text(text.text)
                }
                other => ToolContent::Other(describe(&acp::ContentBlock::Resource(
                    acp::EmbeddedResource::new(other),
                ))),
            },
            other => ToolContent::Other(describe(&other)),
        },
        acp::ToolCallContent::Diff(diff) => ToolContent::Diff {
            path: diff.path.display().to_string(),
            old: diff.old_text,
            new: diff.new_text,
        },
        // Never offered to the agent, so there is no output to show.
        acp::ToolCallContent::Terminal(_) => ToolContent::Other("[terminal]".to_string()),
        _ => ToolContent::Other("[unsupported content]".to_string()),
    }
}

/// The error with its details: many agents put the cause only there.
pub(crate) fn error_text(error: &AcpError) -> String {
    let detail = match &error.data {
        None | Some(serde_json::Value::Null) => return error.to_string(),
        Some(serde_json::Value::String(text)) => text.clone(),
        // The Local Host's marks for programs; its message says it all.
        Some(serde_json::Value::Object(data)) => {
            let mut data = data.clone();
            data.retain(|k, _| k != "reason" && k != "unsent");
            if data.is_empty() {
                return error.to_string();
            }
            serde_json::Value::Object(data).to_string()
        }
        Some(data) => data.to_string(),
    };
    let detail: String = detail.chars().take(MAX_DETAIL_CHARS).collect();
    format!("{error}\n{detail}")
}

pub(crate) fn exit_text(reason: &str, stderr: &str) -> String {
    let lines: Vec<&str> = stderr.trim().lines().collect();
    let tail = lines[lines.len().saturating_sub(MAX_STDERR_LINES)..].join("\n");
    if tail.is_empty() {
        format!("The agent has stopped: {reason}")
    } else {
        format!("The agent has stopped: {reason}\n{tail}")
    }
}

/// Whether every part of the question can be shown. A question shown only in
/// part must not be answered.
pub(crate) fn can_show(request: &acp::CreateElicitationRequest) -> bool {
    let (scope, fields_known) = match &request.mode {
        acp::ElicitationMode::Form(form) => (
            &form.scope,
            form.requested_schema.properties.values().all(is_known),
        ),
        acp::ElicitationMode::Url(url) => (&url.scope, true),
        _ => return false,
    };
    fields_known
        && matches!(
            scope,
            acp::ElicitationScope::Session(_) | acp::ElicitationScope::Request(_)
        )
}

fn is_known(property: &acp::ElicitationPropertySchema) -> bool {
    match property {
        acp::ElicitationPropertySchema::String(_)
        | acp::ElicitationPropertySchema::Number(_)
        | acp::ElicitationPropertySchema::Integer(_)
        | acp::ElicitationPropertySchema::Boolean(_) => true,
        acp::ElicitationPropertySchema::Array(array) => matches!(
            array.items,
            acp::MultiSelectItems::String(_) | acp::MultiSelectItems::Titled(_)
        ),
        _ => false,
    }
}

/// The session a question belongs to; `None` when it belongs to a request.
pub(crate) fn elicitation_session(
    request: &acp::CreateElicitationRequest,
) -> Option<&acp::SessionId> {
    let scope = match &request.mode {
        acp::ElicitationMode::Form(form) => &form.scope,
        acp::ElicitationMode::Url(url) => &url.scope,
        acp::ElicitationMode::Other(other) => &other.scope,
        _ => return None,
    };
    match scope {
        acp::ElicitationScope::Session(scope) => Some(&scope.session_id),
        _ => None,
    }
}
