//! Merging of tool calls and their partial updates.

use acp_client::schema as acp;
use serde_json::Value;

use crate::ToolCall;
use crate::content::tool_content;

/// Where a tool call is shown, and what is known about it so far.
#[derive(Debug, Clone, Default, PartialEq)]
pub(crate) struct ToolSlot {
    /// Index into the session's blocks.
    pub index: usize,
    /// The `tool_call` itself arrived, not only updates of it.
    pub announced: bool,
    /// The agent gave a title; until then the block shows a stand-in.
    pub titled: bool,
    /// A subagent's call: its place among the children of the block's call.
    pub child: Option<usize>,
}

/// What `_meta` says of a call or a text chunk: Claude's ACP adapter in
/// `claudeCode`, our own Codex bridges in `com.subagent/tool`.
#[derive(Debug, Default)]
pub(crate) struct About {
    /// Claude's adapter sent it.
    pub claude: bool,
    /// The call of the subagent it belongs to.
    pub parent: Option<acp::ToolCallId>,
    pub name: Option<String>,
    pub subagent: bool,
    pub exit_code: Option<i32>,
    pub measured: Option<u64>,
    pub stopped: bool,
    pub rejected: bool,
}

impl About {
    pub fn read(meta: Option<&acp::Meta>) -> Self {
        let part = |key: &str| meta.and_then(|meta| meta.get(key));
        let (claude, own) = (part("claudeCode"), part("com.subagent/tool"));
        let text = |value: Option<&Value>, key: &str| {
            let text = value?.get(key)?.as_str()?;
            (!text.is_empty()).then(|| text.to_string())
        };
        let name = text(claude, "toolName").or_else(|| text(own, "name"));
        let number = |key: &str| own.and_then(|own| own.get(key));
        Self {
            claude: claude.is_some(),
            parent: text(claude, "parentToolUseId")
                .or_else(|| text(own, "parent"))
                .map(acp::ToolCallId::new),
            subagent: matches!(text(claude, "toolName").as_deref(), Some("Agent" | "Task"))
                || number("subagent").and_then(Value::as_bool) == Some(true),
            name,
            exit_code: number("exitCode")
                .and_then(Value::as_i64)
                .and_then(|code| i32::try_from(code).ok()),
            measured: number("durationMs").and_then(Value::as_u64),
            rejected: text(claude, "nonExecutionKind").as_deref() == Some("user-rejected")
                || number("rejected").and_then(Value::as_bool) == Some(true),
            stopped: matches!(
                text(claude, "nonExecutionKind").as_deref(),
                Some("interrupted" | "cancelled")
            ) || number("stopped").and_then(Value::as_bool) == Some(true),
        }
    }

    /// Adds what it says to the call; it never takes anything back.
    pub fn add_to(self, tool: &mut ToolCall) -> bool {
        let mut changed = self.subagent && !std::mem::replace(&mut tool.subagent, true);
        changed |= self.stopped && !std::mem::replace(&mut tool.stopped, true);
        changed |= self.rejected && !std::mem::replace(&mut tool.rejected, true);
        if self.name.is_some() {
            changed |= set(&mut tool.name, self.name);
        }
        if self.exit_code.is_some() {
            changed |= set(&mut tool.exit_code, self.exit_code);
        }
        if self.measured.is_some() {
            changed |= set(&mut tool.time.measured, self.measured);
        }
        changed
    }
}

/// The result of a call that the user refused, from Claude's adapter and from
/// Claude Code itself.
const CLAUDE_REFUSED: [&str; 2] = [
    "User refused permission to run tool",
    "The user doesn't want to proceed with this tool use. The tool use was rejected",
];

/// Claude's adapter marks a refused call only live. When it replays one, only
/// the result tells. What a command writes comes after its exit code.
pub(crate) fn note_refusal(tool: &mut ToolCall) -> bool {
    let raw = tool.raw_output.as_ref();
    let text = raw.and_then(|raw| raw.as_str().or_else(|| raw.get(0)?.get("text")?.as_str()));
    let refused = tool.status == acp::ToolCallStatus::Failed
        && text.is_some_and(|text| CLAUDE_REFUSED.iter().any(|said| text.starts_with(said)));
    refused && !std::mem::replace(&mut tool.rejected, true)
}

pub(crate) fn is_finished(status: acp::ToolCallStatus) -> bool {
    matches!(
        status,
        acp::ToolCallStatus::Completed | acp::ToolCallStatus::Failed
    )
}

/// Applies a partial update: fields it does not mention keep their value.
pub(crate) fn merge_update(
    tool: &mut ToolCall,
    titled: &mut bool,
    fields: acp::ToolCallUpdateFields,
) -> bool {
    let mut changed = false;
    if let Some(title) = fields.title.filter(|title| !title.is_empty()) {
        *titled = true;
        changed |= set(&mut tool.title, title);
    }
    if let Some(kind) = fields.kind {
        changed |= set(&mut tool.kind, kind);
    }
    if let Some(status) = fields.status {
        changed |= set(&mut tool.status, status);
    }
    if let Some(content) = fields.content {
        let content = content.into_iter().map(tool_content).collect();
        changed |= set(&mut tool.content, content);
    }
    if let Some(locations) = fields.locations {
        changed |= set(&mut tool.locations, paths(locations));
    }
    if fields.raw_input.is_some() {
        changed |= set(&mut tool.raw_input, fields.raw_input);
    }
    if fields.raw_output.is_some() {
        changed |= set(&mut tool.raw_output, fields.raw_output);
    }
    changed
}

/// Applies a full `tool_call` to a call that is already shown.
///
/// Its first arrival is older than the updates that overtook it, so it only
/// fills gaps. A repeated one replaces what it mentions. It cannot say "not
/// given", so default values count as that, and the status never goes back.
pub(crate) fn merge_call(tool: &mut ToolCall, slot: &mut ToolSlot, call: acp::ToolCall) -> bool {
    let repeated = slot.announced;
    slot.announced = true;
    let mut changed = false;
    if !call.title.is_empty() && (repeated || !slot.titled) {
        slot.titled = true;
        changed |= set(&mut tool.title, call.title);
    }
    if call.kind != acp::ToolKind::Other && (repeated || tool.kind == acp::ToolKind::Other) {
        changed |= set(&mut tool.kind, call.kind);
    }
    if progress(call.status) > progress(tool.status) {
        changed |= set(&mut tool.status, call.status);
    }
    if !call.content.is_empty() && (repeated || tool.content.is_empty()) {
        let content = call.content.into_iter().map(tool_content).collect();
        changed |= set(&mut tool.content, content);
    }
    if !call.locations.is_empty() && (repeated || tool.locations.is_empty()) {
        changed |= set(&mut tool.locations, paths(call.locations));
    }
    if call.raw_input.is_some() && (repeated || tool.raw_input.is_none()) {
        changed |= set(&mut tool.raw_input, call.raw_input);
    }
    if call.raw_output.is_some() && (repeated || tool.raw_output.is_none()) {
        changed |= set(&mut tool.raw_output, call.raw_output);
    }
    changed
}

fn progress(status: acp::ToolCallStatus) -> u8 {
    match status {
        acp::ToolCallStatus::InProgress => 1,
        acp::ToolCallStatus::Completed | acp::ToolCallStatus::Failed => 2,
        _ => 0,
    }
}

fn paths(locations: Vec<acp::ToolCallLocation>) -> Vec<(String, Option<u32>)> {
    locations
        .into_iter()
        .map(|location| (location.path.display().to_string(), location.line))
        .collect()
}

fn set<T: PartialEq>(slot: &mut T, value: T) -> bool {
    let changed = *slot != value;
    if changed {
        *slot = value;
    }
    changed
}
