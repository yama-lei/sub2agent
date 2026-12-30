//! Event streams replayed into a [`Session`], with the disorder real agents
//! and broken connections produce.

#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::collections::{HashMap, HashSet};

use acp_client::{AcpError, AgentEvent, LoadId, PendingRequestId, PromptId, schema as acp};
use pretty_assertions::assert_eq;
use serde::de::DeserializeOwned;
use serde_json::{Value, json};
use sub_core::{
    Block, BlockKind, Effect, Interaction, NoticeLevel, Phase, Queued, Session, Shell, ShellState,
    ToolCall, ToolContent,
};

const SESSION: &str = "s1";

fn parse<T: DeserializeOwned>(value: Value) -> T {
    serde_json::from_value(value).expect("valid ACP JSON")
}

fn session() -> Session {
    Session::new(acp::SessionId::new(SESSION))
}

fn update_for(session: &str, update: Value) -> AgentEvent {
    AgentEvent::SessionUpdate(parse(json!({"sessionId": session, "update": update})))
}

fn update(value: Value) -> AgentEvent {
    update_for(SESSION, value)
}

fn chunk(kind: &str, text: &str) -> AgentEvent {
    update(json!({"sessionUpdate": kind, "content": {"type": "text", "text": text}}))
}

fn chunk_of(kind: &str, message: &str, text: &str) -> AgentEvent {
    update(json!({"sessionUpdate": kind, "messageId": message,
                  "content": {"type": "text", "text": text}}))
}

fn agent(text: &str) -> AgentEvent {
    chunk("agent_message_chunk", text)
}

fn thought(text: &str) -> AgentEvent {
    chunk("agent_thought_chunk", text)
}

fn user(text: &str) -> AgentEvent {
    chunk("user_message_chunk", text)
}

fn tool(id: &str, title: &str) -> AgentEvent {
    update(json!({"sessionUpdate": "tool_call", "toolCallId": id, "title": title}))
}

fn tool_status(id: &str, status: &str) -> AgentEvent {
    update(json!({"sessionUpdate": "tool_call_update", "toolCallId": id, "status": status}))
}

fn plan(entries: &[&str]) -> AgentEvent {
    let entries: Vec<Value> = entries
        .iter()
        .map(|entry| json!({"content": entry, "priority": "medium", "status": "pending"}))
        .collect();
    update(json!({"sessionUpdate": "plan", "entries": entries}))
}

fn finished(id: u64, stop_reason: &str) -> AgentEvent {
    AgentEvent::PromptFinished {
        session_id: acp::SessionId::new(SESSION),
        prompt_id: PromptId(id),
        result: Ok(parse(json!({"stopReason": stop_reason}))),
    }
}

fn failed(id: u64, error: AcpError) -> AgentEvent {
    AgentEvent::PromptFinished {
        session_id: acp::SessionId::new(SESSION),
        prompt_id: PromptId(id),
        result: Err(error),
    }
}

fn loaded(id: u64, result: Result<Value, AcpError>) -> AgentEvent {
    AgentEvent::LoadFinished {
        session_id: acp::SessionId::new(SESSION),
        load_id: LoadId(id),
        result: result.map(parse),
    }
}

fn exited() -> AgentEvent {
    AgentEvent::Exited {
        reason: "agent connection closed".into(),
        stderr: "boom\n".into(),
    }
}

fn permission(id: u64, tool: &str) -> AgentEvent {
    AgentEvent::PermissionRequested {
        id: PendingRequestId(id),
        request: parse(json!({
            "sessionId": SESSION,
            "toolCall": {"toolCallId": tool, "title": format!("Run {tool}")},
            "options": [
                {"optionId": "yes", "name": "Allow", "kind": "allow_once"},
                {"optionId": "no", "name": "Reject", "kind": "reject_once"},
            ],
        })),
    }
}

fn question(id: u64, mut request: Value) -> AgentEvent {
    if request.get("requestId").is_none() && request.get("sessionId").is_none() {
        request["sessionId"] = json!(SESSION);
    }
    AgentEvent::ElicitationRequested {
        id: PendingRequestId(id),
        request: parse(request),
    }
}

fn form(property: Value) -> Value {
    json!({"mode": "form", "message": "Who?",
           "requestedSchema": {"type": "object", "properties": {"name": property}}})
}

fn resolved(id: u64) -> AgentEvent {
    AgentEvent::PendingRequestResolved {
        id: PendingRequestId(id),
    }
}

/// Applies events that must not ask the UI to do anything.
fn feed(session: &mut Session, events: impl IntoIterator<Item = AgentEvent>) {
    for event in events {
        assert_eq!(session.apply(event), vec![]);
    }
}

/// Submits `text` in an idle session and reports the prompt as sent.
fn start(session: &mut Session, text: &str, id: u64) {
    assert_eq!(
        session.submit(text.into()),
        vec![Effect::Prompt(text.into())]
    );
    session.prompt_sent(PromptId(id));
    assert_eq!(session.phase(), Phase::Running);
}

fn tool_block<'a>(session: &'a Session, id: &str) -> &'a ToolCall {
    let mut found = session
        .blocks()
        .iter()
        .filter_map(|block| match &block.kind {
            BlockKind::Tool(tool) if tool.id == id => Some(&**tool),
            _ => None,
        });
    let tool = found.next().expect("tool block");
    assert!(found.next().is_none(), "{id} is shown twice");
    tool
}

/// The conversation in short form, one line per block.
fn outline(session: &Session) -> Vec<String> {
    session.blocks().iter().map(line).collect()
}

fn line(block: &Block) -> String {
    let mark = |open: &bool| if *open { "…" } else { "" };
    match &block.kind {
        BlockKind::User(text) => format!("user: {text}"),
        BlockKind::Agent { text, open } => format!("agent: {text}{}", mark(open)),
        BlockKind::Thought { text, open } => format!("thought: {text}{}", mark(open)),
        BlockKind::Tool(tool) => format!("tool: {} {:?}", tool.title, tool.status),
        BlockKind::Plan(entries) => format!(
            "plan: {}",
            entries
                .iter()
                .map(|entry| entry.text.as_str())
                .collect::<Vec<_>>()
                .join(", ")
        ),
        BlockKind::Asked(asked) => format!("asked: {:?}", asked.outcome),
        BlockKind::Shell(shell) => format!("shell: {} {:?}", shell.command, shell.state),
        BlockKind::Notice { level, text } => format!("{level:?}: {text}"),
    }
}

// --- Messages ---

/// Codex sends a message with one space before many of its tool calls.
#[test]
fn a_blank_message_does_not_part_tool_calls() {
    let mut s = session();
    let _ = s.apply(tool("a", "Read a"));
    let _ = s.apply(chunk_of("agent_message_chunk", "m1", " "));
    let _ = s.apply(chunk_of("agent_thought_chunk", "t1", "\n"));
    let _ = s.apply(tool("b", "Read b"));
    assert_eq!(s.blocks().len(), 2);
    // White space inside a message still counts.
    for text in ["one", " ", "two"] {
        let _ = s.apply(chunk_of("agent_message_chunk", "m2", text));
    }
    assert!(matches!(&s.blocks()[2].kind, BlockKind::Agent { text, .. } if text == "one two"));
}

#[test]
fn chunks_merge_until_another_kind_arrives() {
    let mut s = session();
    start(&mut s, "hi", 1);
    feed(&mut s, [thought("a"), thought("b"), agent("c"), agent("d")]);
    assert_eq!(outline(&s), ["user: hi", "thought: ab", "agent: cd…"]);
    feed(
        &mut s,
        [tool("t", "Run"), agent("e"), finished(1, "end_turn")],
    );
    assert_eq!(
        outline(&s),
        [
            "user: hi",
            "thought: ab",
            "agent: cd",
            "tool: Run Pending",
            "agent: e"
        ]
    );
    assert_eq!(s.phase(), Phase::Idle);
}

#[test]
fn a_new_message_id_starts_a_new_block() {
    let mut s = session();
    let kind = "agent_message_chunk";
    feed(
        &mut s,
        [
            chunk_of(kind, "m1", "a"),
            chunk_of(kind, "m1", "b"),
            chunk_of(kind, "m2", "c"),
        ],
    );
    assert_eq!(outline(&s), ["agent: ab", "agent: c…"]);
}

#[test]
fn metadata_does_not_split_a_message() {
    let mut s = session();
    feed(
        &mut s,
        [
            agent("```\n"),
            update(json!({"sessionUpdate": "usage_update", "used": 5, "size": 10})),
            update(json!({"sessionUpdate": "available_commands_update", "availableCommands": []})),
            update(json!({"sessionUpdate": "current_mode_update", "currentModeId": "plan"})),
            update(json!({"sessionUpdate": "config_option_update", "configOptions": []})),
            update(json!({"sessionUpdate": "session_info_update", "title": "T"})),
            agent("code"),
        ],
    );
    assert_eq!(outline(&s), ["agent: ```\ncode…"]);
}

#[test]
fn an_update_of_an_earlier_block_separates_messages_but_not_one_message() {
    let mut s = session();
    feed(
        &mut s,
        [
            tool("t", "Run"),
            agent("one."),
            tool_status("t", "completed"),
            agent("two."),
        ],
    );
    assert_eq!(
        outline(&s),
        ["tool: Run Completed", "agent: one.", "agent: two.…"]
    );
    let kind = "agent_message_chunk";
    feed(
        &mut s,
        [
            chunk_of(kind, "m", "thr"),
            tool_status("t", "failed"),
            chunk_of(kind, "m", "ee"),
        ],
    );
    assert_eq!(outline(&s)[2..], ["agent: two.three…"]);
}

#[test]
fn empty_chunks_show_nothing() {
    let mut s = session();
    feed(&mut s, [agent(""), thought("x"), agent(""), thought("y")]);
    assert_eq!(outline(&s), ["thought: xy…"]);
}

#[test]
fn other_content_is_named() {
    let mut s = session();
    feed(
        &mut s,
        [update(json!({"sessionUpdate": "agent_message_chunk",
            "content": {"type": "image", "data": "AAAA", "mimeType": "image/png"}}))],
    );
    assert_eq!(outline(&s), ["agent: [image: image/png]…"]);
}

#[test]
fn echo_of_the_own_message_is_not_shown_twice() {
    for echo in [
        vec!["fix größe"],
        vec!["fix ", "grö", "ße"],
        vec!["fix größe\n"],
    ] {
        let mut s = session();
        start(&mut s, "fix größe", 1);
        feed(&mut s, echo.iter().map(|text| user(text)));
        feed(&mut s, [agent("ok")]);
        // Late and repeated echoes as well, and they do not split the answer.
        feed(&mut s, echo.iter().map(|text| user(text)));
        feed(&mut s, [agent("ay")]);
        assert_eq!(outline(&s), ["user: fix größe", "agent: okay…"], "{echo:?}");
    }
}

#[test]
fn a_different_user_message_in_a_turn_is_shown_whole() {
    let mut s = session();
    start(&mut s, "fix this", 1);
    feed(&mut s, [user("fix "), user("that"), agent("ok")]);
    assert_eq!(
        outline(&s),
        ["user: fix this", "user: fix that", "agent: ok…"]
    );
}

// --- Tool calls ---

#[test]
fn partial_update_keeps_the_other_fields() {
    let mut s = session();
    feed(
        &mut s,
        [
            update(
                json!({"sessionUpdate": "tool_call", "toolCallId": "t", "title": "Edit a",
                "kind": "edit", "status": "in_progress",
                "content": [{"type": "diff", "path": "/a", "oldText": "x", "newText": "y"}],
                "locations": [{"path": "/a", "line": 3}], "rawInput": {"p": 1}}),
            ),
            tool_status("t", "completed"),
            update(
                json!({"sessionUpdate": "tool_call_update", "toolCallId": "t",
                "rawOutput": {"ok": true}}),
            ),
        ],
    );
    assert_eq!(
        tool_block(&s, "t"),
        &ToolCall {
            title: "Edit a".into(),
            kind: acp::ToolKind::Edit,
            status: acp::ToolCallStatus::Completed,
            content: vec![ToolContent::Diff {
                path: "/a".into(),
                old: Some("x".into()),
                new: "y".into()
            }],
            locations: vec![("/a".into(), Some(3))],
            raw_input: Some(json!({"p": 1})),
            raw_output: Some(json!({"ok": true})),
            ..ToolCall::new("t")
        }
    );
    feed(
        &mut s,
        [update(
            json!({"sessionUpdate": "tool_call_update", "toolCallId": "t", "content": []}),
        )],
    );
    assert!(
        tool_block(&s, "t").content.is_empty(),
        "replaced by nothing"
    );
}

#[test]
fn late_tool_call_does_not_undo_its_updates() {
    let mut s = session();
    feed(
        &mut s,
        [
            update(
                json!({"sessionUpdate": "tool_call_update", "toolCallId": "t",
                "status": "completed", "content": [
                    {"type": "content", "content": {"type": "text", "text": "done"}}]}),
            ),
            update(
                json!({"sessionUpdate": "tool_call", "toolCallId": "t", "title": "Run ls",
                "kind": "execute", "status": "pending", "rawInput": {"cmd": "ls"}}),
            ),
        ],
    );
    let tool = tool_block(&s, "t");
    assert_eq!(tool.title, "Run ls");
    assert_eq!(tool.kind, acp::ToolKind::Execute);
    assert_eq!(tool.status, acp::ToolCallStatus::Completed);
    assert_eq!(tool.content, [ToolContent::Text("done".into())]);
    assert_eq!(tool.raw_input, Some(json!({"cmd": "ls"})));
}

#[test]
fn duplicate_tool_call_changes_nothing() {
    let mut s = session();
    feed(&mut s, [tool("t", "Run"), tool_status("t", "completed")]);
    let before = s.blocks().to_vec();
    feed(&mut s, [tool("t", "Run"), tool_status("t", "completed")]);
    assert_eq!(
        s.blocks(),
        before,
        "same revision, nothing to lay out again"
    );
}

#[test]
fn tool_id_reused_in_a_later_turn_keeps_the_history() {
    let mut s = session();
    start(&mut s, "a", 1);
    feed(
        &mut s,
        [
            tool("1", "Run a"),
            tool_status("1", "completed"),
            finished(1, "end_turn"),
        ],
    );
    start(&mut s, "b", 2);
    feed(
        &mut s,
        [tool("1", "Run b"), tool_status("1", "in_progress")],
    );
    assert_eq!(
        outline(&s),
        [
            "user: a",
            "tool: Run a Completed",
            "user: b",
            "tool: Run b InProgress"
        ]
    );
}

#[test]
fn background_tool_finishes_in_a_later_turn() {
    let mut s = session();
    start(&mut s, "a", 1);
    feed(&mut s, [tool("bg", "Serve"), finished(1, "end_turn")]);
    start(&mut s, "b", 2);
    feed(&mut s, [tool_status("bg", "completed")]);
    assert_eq!(outline(&s), ["user: a", "tool: Serve Completed", "user: b"]);
}

// --- Plans, notices, compaction ---

#[test]
fn plan_is_updated_in_place_within_a_turn() {
    let mut s = session();
    start(&mut s, "a", 1);
    feed(
        &mut s,
        [
            plan(&[]),
            plan(&["x"]),
            agent("hm"),
            plan(&["x", "y"]),
            finished(1, "end_turn"),
        ],
    );
    start(&mut s, "b", 2);
    feed(&mut s, [plan(&["z"])]);
    assert_eq!(
        outline(&s),
        ["user: a", "plan: x, y", "agent: hm", "user: b", "plan: z"]
    );
}

#[test]
fn notices_keep_their_level() {
    let mut s = session();
    let notice = |severity: &str| {
        update(json!({"sessionUpdate": "notice", "severity": severity,
                      "title": "T", "description": "D"}))
    };
    feed(
        &mut s,
        [
            notice("info"),
            notice("warning"),
            notice("error"),
            notice("_mine"),
        ],
    );
    assert_eq!(
        outline(&s),
        ["Info: T\nD", "Warning: T\nD", "Error: T\nD", "Info: T\nD"]
    );
}

#[test]
fn compaction_is_one_notice_that_changes() {
    let compaction = |id: &str, status: &str| {
        update(
            json!({"sessionUpdate": "compaction_update", "compactionId": id,
                      "status": status, "error": "too big"}),
        )
    };
    let mut s = session();
    start(&mut s, "/compact", 1);
    feed(
        &mut s,
        [
            compaction("c1", "in_progress"),
            update(
                json!({"sessionUpdate": "compaction_summary_chunk", "compactionId": "c1",
                          "content": {"type": "text", "text": "secret summary"}}),
            ),
            compaction("c1", "completed"),
            compaction("c2", "failed"),
            compaction("c3", "in_progress"),
            compaction("c3", "_paused"),
        ],
    );
    assert_eq!(
        outline(&s)[1..],
        [
            "Info: The conversation was compacted.",
            "Warning: Compaction failed: too big",
            "Info: Compacting the conversation…",
        ]
    );
    feed(&mut s, [exited()]);
    assert_eq!(outline(&s)[3], "Info: Compaction was cancelled.");
}

// --- Session metadata ---

#[test]
fn metadata_is_kept_and_patched() {
    let mut s = session();
    assert_eq!((s.usage(), s.title()), (None, None), "unknown is not zero");
    s.set_modes(parse(
        json!({"currentModeId": "default", "availableModes": [
        {"id": "default", "name": "Default"}, {"id": "plan", "name": "Plan"}]}),
    ));
    feed(
        &mut s,
        [
            update(json!({"sessionUpdate": "session_info_update", "title": "T",
                          "updatedAt": "2026-01-01T00:00:00Z"})),
            update(json!({"sessionUpdate": "session_info_update",
                          "updatedAt": "2026-01-02T00:00:00Z"})),
            update(
                json!({"sessionUpdate": "usage_update", "used": 5, "size": 10,
                          "cost": {"amount": 0.5, "currency": "USD"}}),
            ),
            update(json!({"sessionUpdate": "usage_update", "used": 6, "size": 10})),
            update(json!({"sessionUpdate": "current_mode_update", "currentModeId": "plan"})),
            update(
                json!({"sessionUpdate": "available_commands_update", "availableCommands": [
                {"name": "help", "description": "Help"}]}),
            ),
            update(
                json!({"sessionUpdate": "config_option_update", "configOptions": [
                {"id": "fast", "name": "Fast", "type": "boolean", "currentValue": true}]}),
            ),
        ],
    );
    assert_eq!(s.title(), Some("T"));
    assert_eq!(s.updated_at(), Some("2026-01-02T00:00:00Z"));
    let usage = s.usage().expect("usage");
    assert_eq!(usage.used, 6);
    assert_eq!(usage.cost.as_ref().map(|cost| cost.amount), Some(0.5));
    assert_eq!(s.current_mode(), Some(&acp::SessionModeId::new("plan")));
    assert_eq!(s.modes().len(), 2);
    assert_eq!(s.commands().len(), 1);
    assert_eq!(s.config_options().len(), 1);
    assert!(s.blocks().is_empty());
    feed(
        &mut s,
        [update(
            json!({"sessionUpdate": "session_info_update", "title": null}),
        )],
    );
    assert_eq!(s.title(), None);
}

// --- Turns and queue ---

fn typed(queue: &[Queued]) -> Vec<String> {
    queue.iter().map(Queued::typed).collect()
}

#[test]
fn queue_sends_one_message_per_turn() {
    let mut s = session();
    start(&mut s, "a", 1);
    for text in ["b", "c", "d"] {
        assert_eq!(s.submit(text.into()), vec![]);
    }
    assert_eq!(typed(s.queue()), ["b", "c", "d"]);
    assert_eq!(
        s.apply(finished(1, "end_turn")),
        vec![Effect::Prompt("b".into())]
    );
    s.prompt_sent(PromptId(2));
    assert_eq!(typed(s.queue()), ["c", "d"]);
    assert_eq!(
        s.apply(finished(2, "end_turn")),
        vec![Effect::Prompt("c".into())]
    );
    assert_eq!(typed(&s.take_back()), ["d"]);
    s.prompt_sent(PromptId(3));
    feed(&mut s, [finished(3, "end_turn")]);
    assert_eq!(outline(&s), ["user: a", "user: b", "user: c"]);
    assert_eq!(s.phase(), Phase::Idle);
}

#[test]
fn queue_waits_for_the_user_after_an_abnormal_end() {
    type End = fn() -> AgentEvent;
    let ends: [(End, &str); 5] = [
        (
            || finished(1, "max_tokens"),
            "Warning: The agent stopped: the token limit was reached.",
        ),
        (
            || finished(1, "max_turn_requests"),
            "Warning: The agent stopped: the limit of requests per turn was reached.",
        ),
        (
            || finished(1, "refusal"),
            "Warning: The agent refused to continue.",
        ),
        (
            || failed(1, AcpError::new(-32603, "Internal error")),
            "Error: Internal error",
        ),
        (
            || {
                let mut error = AcpError::new(-32603, "Internal error");
                error.data = Some(json!("disk full"));
                failed(1, error)
            },
            "Error: Internal error\ndisk full",
        ),
    ];
    for (end, notice) in ends {
        let mut s = session();
        start(&mut s, "a", 1);
        assert_eq!(s.submit("b".into()), vec![]);
        assert!(!s.queue_paused());
        feed(&mut s, [end()]);
        assert_eq!(outline(&s), ["user: a", notice]);
        assert_eq!((s.phase(), s.queue_paused()), (Phase::Idle, true));
        assert_eq!(typed(s.queue()), ["b"]);
        assert_eq!(s.resume_queue(), vec![Effect::Prompt("b".into())]);
        assert_eq!((s.phase(), s.queue_paused()), (Phase::Running, false));
        assert_eq!(s.resume_queue(), vec![], "nothing to resume in a turn");
    }
}

#[test]
fn new_message_goes_before_a_paused_queue() {
    let mut s = session();
    start(&mut s, "a", 1);
    assert_eq!(s.submit("b".into()), vec![]);
    feed(&mut s, [finished(1, "refusal")]);
    start(&mut s, "now", 2);
    assert_eq!(
        s.apply(finished(2, "end_turn")),
        vec![Effect::Prompt("b".into())]
    );
}

#[test]
fn late_finish_does_not_end_a_newer_turn() {
    let mut s = session();
    start(&mut s, "a", 1);
    feed(&mut s, [finished(1, "end_turn"), finished(1, "end_turn")]);
    assert_eq!(s.submit("b".into()), vec![Effect::Prompt("b".into())]);
    feed(&mut s, [finished(1, "end_turn")]);
    s.prompt_sent(PromptId(2));
    feed(
        &mut s,
        [
            finished(1, "cancelled"),
            failed(1, AcpError::new(-1, "late")),
        ],
    );
    assert_eq!(s.phase(), Phase::Running);
    assert_eq!(outline(&s), ["user: a", "user: b"]);
    feed(&mut s, [finished(2, "end_turn")]);
    assert_eq!(s.phase(), Phase::Idle);
}

#[test]
fn failed_send_returns_to_idle_and_keeps_the_queue() {
    let mut s = session();
    assert_eq!(s.submit("a".into()), vec![Effect::Prompt("a".into())]);
    assert_eq!(s.submit("b".into()), vec![]);
    s.prompt_failed("closed");
    assert_eq!(
        outline(&s),
        ["user: a", "Error: The message could not be sent: closed"]
    );
    assert!(s.queue_paused());
    s.prompt_failed("again");
    assert_eq!(s.blocks().len(), 2, "only a message being sent can fail");
}

#[test]
fn cancel_is_sent_once_and_ends_open_work() {
    let mut s = session();
    assert_eq!(s.cancel(), vec![], "nothing runs");
    start(&mut s, "a", 1);
    feed(
        &mut s,
        [tool("done", "A"), tool_status("done", "completed")],
    );
    feed(&mut s, [tool("open", "B"), permission(7, "open")]);
    assert_eq!(s.cancel(), vec![Effect::Cancel]);
    assert_eq!((s.phase(), s.interaction()), (Phase::Cancelling, None));
    assert_eq!(s.cancel(), vec![]);
    assert_eq!(
        s.answer_permission(
            PendingRequestId(7),
            Some(&acp::PermissionOptionId::new("yes"))
        ),
        vec![],
        "the connection already answered it"
    );
    // A question that was on its way gets the answer the protocol demands.
    assert_eq!(
        s.apply(permission(8, "open")),
        vec![Effect::AnswerPermission {
            id: PendingRequestId(8),
            outcome: acp::RequestPermissionOutcome::Cancelled
        }]
    );
    assert_eq!(s.submit("next".into()), vec![], "queued");
    feed(&mut s, [agent("bye"), resolved(7)]);
    assert_eq!(
        s.apply(finished(1, "cancelled")),
        vec![Effect::Prompt("next".into())]
    );
    assert_eq!(
        outline(&s),
        [
            "user: a",
            "tool: A Completed",
            "tool: Run open Failed",
            "agent: bye",
            "Info: Interrupted.",
            "user: next"
        ]
    );
}

#[test]
fn the_queue_goes_on_after_an_interruption() {
    let cancelled = || failed(1, AcpError::new(AcpError::REQUEST_CANCELLED, "x"));
    let ends = [
        finished(1, "cancelled"),
        cancelled(),
        // The turn was over before the agent heard of it.
        finished(1, "end_turn"),
    ];
    for end in ends {
        let mut s = session();
        start(&mut s, "a", 1);
        assert_eq!(s.submit("b".into()), vec![]);
        assert_eq!(s.cancel(), vec![Effect::Cancel]);
        assert_eq!(s.apply(end), vec![Effect::Prompt("b".into())]);
    }
}

fn report(text: &str) -> acp::ContentBlock {
    text.to_string().into()
}

#[test]
fn a_command_waits_for_the_turn_and_its_output_goes_with_the_next_message() {
    let mut s = session();
    start(&mut s, "a", 1);
    assert_eq!(s.submit_shell("ls".into()), vec![]);
    assert_eq!(s.submit("b".into()), vec![]);
    assert_eq!(typed(s.queue()), ["!ls", "b"]);
    assert_eq!(
        s.apply(finished(1, "end_turn")),
        vec![Effect::Shell("ls".into())]
    );
    s.shell_output("one\n");
    s.shell_output("two\n");
    assert_eq!(s.shell().expect("shell").output, "one\ntwo\n");
    let effects = s.shell_finished(ShellState::Exited(Some(0)), "ran ls".into());
    let [Effect::Prompt(message)] = &effects[..] else {
        panic!("{effects:?}");
    };
    assert_eq!(message.text, "b");
    assert_eq!(message.content, [report("ran ls"), report("b")]);
    s.prompt_sent(PromptId(2));
    // The agent may send back all it got.
    feed(&mut s, [user("ran ls"), user("b"), agent("ok")]);
    assert_eq!(
        outline(&s),
        [
            "user: a",
            "shell: ls Exited(Some(0))",
            "user: b",
            "agent: ok…"
        ]
    );
    assert!(!s.has_reports());
}

#[test]
fn output_never_hides_that_a_message_is_a_command_of_the_agent() {
    let mut s = session();
    assert_eq!(
        s.submit_shell("ls".into()),
        vec![Effect::Shell("ls".into())]
    );
    assert_eq!(s.shell_finished(ShellState::Stopped, "r".into()), vec![]);
    start(&mut s, "/compact", 1);
    assert!(s.has_reports());
    feed(&mut s, [finished(1, "end_turn")]);
    // Enter without a text sends the output alone.
    let effects = s.submit("".into());
    let [Effect::Prompt(message)] = &effects[..] else {
        panic!("{effects:?}");
    };
    assert_eq!(message.content, [report("r")]);
    assert_eq!(outline(&s), ["shell: ls Stopped", "user: /compact"]);
}

#[test]
fn taking_the_queue_back_leaves_commands_until_they_are_alone() {
    let mut s = session();
    start(&mut s, "a", 1);
    for text in ["b", "c"] {
        assert_eq!(s.submit(text.into()), vec![]);
        assert_eq!(s.submit_shell(text.into()), vec![]);
    }
    assert_eq!(typed(&s.take_back()), ["b", "c"]);
    assert_eq!(typed(&s.take_back()), ["!c"]);
    assert_eq!(typed(s.queue()), ["!b"]);
}

#[test]
fn a_flood_of_output_keeps_its_end() {
    let mut s = session();
    assert_eq!(s.submit_shell("yes".into()).len(), 1);
    for _ in 0..100 {
        s.shell_output(&"größe\n".repeat(1000));
    }
    let shell = s.shell().expect("shell");
    assert!(shell.cut && shell.output.len() <= 2 * Shell::KEEP);
    assert!(shell.output.starts_with("größe\n"));
}

#[test]
fn cancel_before_the_prompt_id_is_known() {
    let mut s = session();
    assert_eq!(s.submit("a".into()), vec![Effect::Prompt("a".into())]);
    assert_eq!(s.cancel(), vec![Effect::Cancel]);
    s.prompt_sent(PromptId(1));
    feed(
        &mut s,
        [failed(1, AcpError::new(AcpError::REQUEST_CANCELLED, "x"))],
    );
    assert_eq!(outline(&s), ["user: a", "Info: Interrupted."]);
    assert_eq!(s.phase(), Phase::Idle);
}

#[test]
fn blank_messages_are_not_sent() {
    let mut s = session();
    assert_eq!(s.submit(" \n".into()), vec![]);
    assert_eq!((s.phase(), s.blocks().len()), (Phase::Idle, 0));
}

#[test]
fn exit_in_the_middle_closes_everything() {
    let mut s = session();
    start(&mut s, "a", 1);
    feed(&mut s, [tool("t", "Run"), permission(7, "t"), agent("hal")]);
    assert_eq!(s.submit("b".into()), vec![]);
    feed(&mut s, [exited()]);
    let end = [
        "user: a",
        "tool: Run t Failed",
        "agent: hal",
        "Error: The agent has stopped: agent connection closed\nboom",
    ];
    assert_eq!(outline(&s), end);
    assert_eq!((s.phase(), s.interaction()), (Phase::Exited, None));
    feed(
        &mut s,
        [
            agent("zombie"),
            finished(1, "end_turn"),
            permission(8, "t"),
            exited(),
        ],
    );
    assert_eq!(s.cancel(), vec![]);
    assert_eq!(s.resume_queue(), vec![]);
    assert_eq!(s.submit("c".into()), vec![]);
    s.load_started(LoadId(9));
    s.prompt_sent(PromptId(9));
    s.prompt_failed("x");
    assert_eq!(
        (outline(&s), s.phase()),
        (end.map(String::from).to_vec(), Phase::Exited)
    );
    assert_eq!(typed(&s.take_back()), ["b", "c"], "typed text is not lost");
}

// --- Questions ---

#[test]
fn permissions_are_answered_once_and_in_order() {
    let mut s = session();
    start(&mut s, "a", 1);
    feed(
        &mut s,
        [permission(7, "t"), permission(8, "u"), permission(7, "t")],
    );
    assert_eq!(s.interactions().len(), 2);
    assert!(matches!(
        s.interaction(),
        Some(Interaction::Permission {
            id: PendingRequestId(7),
            ..
        })
    ));
    // The request alone already shows what it is about.
    assert_eq!(tool_block(&s, "t").title, "Run t");

    let yes = acp::PermissionOptionId::new("yes");
    let forged = acp::PermissionOptionId::new("allow_everything");
    assert_eq!(
        s.answer_permission(PendingRequestId(7), Some(&forged)),
        vec![]
    );
    assert_eq!(s.interactions().len(), 2, "still waiting for a real answer");
    assert_eq!(
        s.answer_permission(PendingRequestId(7), Some(&yes)),
        vec![Effect::AnswerPermission {
            id: PendingRequestId(7),
            outcome: acp::RequestPermissionOutcome::Selected(acp::SelectedPermissionOutcome::new(
                "yes"
            )),
        }]
    );
    assert_eq!(s.answer_permission(PendingRequestId(7), Some(&yes)), vec![]);
    feed(&mut s, [permission(7, "t")]);
    assert_eq!(s.interactions().len(), 1, "an answered question stays gone");
    assert_eq!(
        s.answer_permission(PendingRequestId(8), None),
        vec![Effect::AnswerPermission {
            id: PendingRequestId(8),
            outcome: acp::RequestPermissionOutcome::Cancelled
        }]
    );
    assert_eq!(s.interaction(), None);
}

#[test]
fn withdrawn_question_disappears_even_if_it_arrives_late() {
    let mut s = session();
    feed(
        &mut s,
        [
            permission(7, "t"),
            resolved(7),
            resolved(8),
            permission(8, "t"),
        ],
    );
    assert_eq!(s.interaction(), None);
    assert_eq!(s.answer_permission(PendingRequestId(8), None), vec![]);
}

#[test]
fn form_is_answered_once() {
    let mut s = session();
    feed(&mut s, [question(7, form(json!({"type": "string"})))]);
    let id = PendingRequestId(7);
    let answer = || acp::CreateElicitationResponse::new(acp::ElicitationAction::Decline);
    assert_eq!(s.answer_permission(id, None), vec![], "not a permission");
    assert_eq!(
        s.answer_elicitation(id, answer()),
        vec![Effect::AnswerElicitation {
            id,
            response: answer()
        }]
    );
    assert_eq!(s.answer_elicitation(id, answer()), vec![]);
}

#[test]
fn unknown_questions_are_declined_and_noted() {
    for request in [
        json!({"mode": "_hologram", "message": "Who?"}),
        form(json!({"type": "_color"})),
        form(json!({"type": "array", "items": {"type": "_color"}})),
    ] {
        let mut s = session();
        assert_eq!(
            s.apply(question(7, request.clone())),
            vec![Effect::AnswerElicitation {
                id: PendingRequestId(7),
                response: acp::CreateElicitationResponse::new(acp::ElicitationAction::Decline),
            }],
            "{request}"
        );
        assert_eq!(s.interaction(), None);
        assert!(matches!(
            &s.blocks()[0].kind,
            BlockKind::Notice { level: NoticeLevel::Warning, text } if text.contains("Who?")
        ));
    }
}

#[test]
fn completed_link_is_reported_only_after_consent() {
    let done = || AgentEvent::ElicitationCompleted(parse(json!({"elicitationId": "e1"})));
    let mut s = session();
    feed(&mut s, [done()]);
    feed(
        &mut s,
        [question(
            7,
            json!({"mode": "url", "message": "Log in", "elicitationId": "e1",
                   "url": "https://example.com"}),
        )],
    );
    let accept = acp::CreateElicitationResponse::new(acp::ElicitationAction::Accept(
        acp::ElicitationAcceptAction::new(),
    ));
    assert_eq!(s.answer_elicitation(PendingRequestId(7), accept).len(), 1);
    feed(&mut s, [done(), done()]);
    assert_eq!(outline(&s), ["Info: The step in the browser is complete."]);
}

#[test]
fn question_of_another_request_survives_the_cancel() {
    let mut s = session();
    start(&mut s, "a", 1);
    let mut request = form(json!({"type": "string"}));
    request["requestId"] = json!(3);
    feed(
        &mut s,
        [
            question(7, form(json!({"type": "string"}))),
            question(8, request),
        ],
    );
    assert_eq!(s.cancel(), vec![Effect::Cancel]);
    assert!(matches!(
        s.interactions(),
        [Interaction::Elicitation {
            id: PendingRequestId(8),
            ..
        }]
    ));
}

// --- History ---

#[test]
fn history_is_replayed_and_messages_wait_for_it() {
    let mut s = session();
    s.load_started(LoadId(3));
    assert!(s.loading());
    feed(
        &mut s,
        [
            user("hel"),
            user("lo"),
            agent("hi"),
            plan(&["x"]),
            tool("1", "Run"),
            tool_status("1", "completed"),
            user("more"),
            plan(&["y"]),
            tool("1", "Again"),
        ],
    );
    assert_eq!(s.submit("next".into()), vec![]);
    assert!(!s.queue_paused());
    feed(&mut s, [loaded(2, Ok(json!({})))]);
    assert!(s.loading(), "that was another load");
    assert_eq!(
        s.apply(loaded(
            3,
            Ok(json!({"modes": {"currentModeId": "plan", "availableModes": []}}))
        )),
        vec![Effect::Prompt("next".into())]
    );
    assert_eq!(s.current_mode(), Some(&acp::SessionModeId::new("plan")));
    assert_eq!(
        outline(&s),
        [
            "user: hello",
            "agent: hi",
            "plan: x",
            "tool: Run Completed",
            "user: more",
            "plan: y",
            "tool: Again Pending",
            "user: next",
        ]
    );
}

#[test]
fn failed_load_is_shown_and_sends_nothing() {
    let mut s = session();
    s.load_started(LoadId(3));
    assert_eq!(s.submit("next".into()), vec![]);
    feed(&mut s, [loaded(3, Err(AcpError::new(-32002, "gone")))]);
    assert_eq!(
        outline(&s),
        ["Error: The history could not be loaded: gone (code -32002)"]
    );
    assert!(!s.loading() && s.queue_paused());
}

// --- Whole streams ---

#[test]
fn events_of_other_sessions_change_nothing() {
    let mut s = session();
    start(&mut s, "a", 1);
    feed(
        &mut s,
        [
            update_for(
                "other",
                json!({"sessionUpdate": "tool_call", "toolCallId": "t", "title": "T"}),
            ),
            AgentEvent::PromptFinished {
                session_id: acp::SessionId::new("other"),
                prompt_id: PromptId(1),
                result: Ok(parse(json!({"stopReason": "end_turn"}))),
            },
            question(
                9,
                json!({"mode": "_x", "message": "m", "sessionId": "other"}),
            ),
        ],
    );
    assert_eq!(
        (outline(&s), s.phase()),
        (vec!["user: a".into()], Phase::Running)
    );
}

/// Small deterministic generator (xorshift), so a failure names its seed.
struct Random(u64);

impl Random {
    fn below(&mut self, n: u64) -> u64 {
        self.0 ^= self.0 << 13;
        self.0 ^= self.0 >> 7;
        self.0 ^= self.0 << 17;
        self.0 % n
    }
}

/// One random step: an event, possibly repeated or stale, or a user action.
fn step(random: &mut Random, session: &mut Session, sent: &mut u64) -> Vec<Effect> {
    let id = random.below(12);
    let name = format!("t{}", random.below(6));
    let event = match random.below(24) {
        0..=3 => agent("word "),
        4 => thought("hm "),
        5 => user("ms"),
        6 | 7 => tool(&name, "Run"),
        8 => tool_status(&name, "in_progress"),
        9 => tool_status(&name, "completed"),
        10 => plan(&["x", &name]),
        11 => update(json!({"sessionUpdate": "usage_update", "used": id, "size": 100})),
        12 => permission(id, &name),
        13 => question(id, form(json!({"type": "string"}))),
        14 => question(id, json!({"mode": "_x", "message": "m"})),
        15 => resolved(id),
        16 => finished(random.below(*sent + 1), "end_turn"),
        17 => finished(random.below(*sent + 1), "cancelled"),
        18 => return session.submit("msg".into()),
        19 => return session.cancel(),
        20 => return session.resume_queue(),
        21 => return session.submit_shell("cmd".into()),
        22 => return session.shell_finished(ShellState::Exited(Some(1)), "r".into()),
        _ => {
            return match session.interaction() {
                Some(Interaction::Permission { id, .. }) => {
                    let option = acp::PermissionOptionId::new("no");
                    session.answer_permission(*id, Some(&option))
                }
                Some(Interaction::Elicitation { id, .. }) => session.answer_elicitation(
                    *id,
                    acp::CreateElicitationResponse::new(acp::ElicitationAction::Cancel),
                ),
                None => Vec::new(),
            };
        }
    };
    session.apply(event)
}

#[test]
fn random_streams_are_deterministic_and_keep_the_invariants() {
    for seed in 1..=300 {
        let (mut a, mut b) = (Random(seed), Random(seed));
        let (mut one, mut two) = (session(), session());
        let (mut sent, mut sent_two) = (0, 0);
        let mut answered = HashSet::new();
        let mut seen: HashMap<_, Block> = HashMap::new();
        for _ in 0..200 {
            let running = one.phase() == Phase::Running;
            let effects = step(&mut a, &mut one, &mut sent);
            assert_eq!(
                effects,
                step(&mut b, &mut two, &mut sent_two),
                "seed {seed}"
            );
            for effect in &effects {
                match effect {
                    Effect::Prompt(_) => {
                        sent += 1;
                        sent_two += 1;
                        one.prompt_sent(PromptId(sent));
                        two.prompt_sent(PromptId(sent));
                    }
                    Effect::Shell(_) => assert!(one.shell_running()),
                    Effect::Cancel => assert!(running, "seed {seed}"),
                    Effect::Return(_) => panic!("seed {seed}: nothing was unsent"),
                    Effect::AnswerPermission { id, .. } | Effect::AnswerElicitation { id, .. } => {
                        assert!(answered.insert(*id), "seed {seed}: {id:?} answered twice");
                    }
                }
            }
            assert_eq!(one, two, "seed {seed}");
            for (index, block) in one.blocks().iter().enumerate() {
                let open = matches!(
                    block.kind,
                    BlockKind::Agent { open: true, .. } | BlockKind::Thought { open: true, .. }
                );
                assert!(!open || index + 1 == one.blocks().len(), "seed {seed}");
                if let Some(old) = seen.insert(block.id, block.clone()) {
                    assert!(block.rev >= old.rev, "seed {seed}");
                    assert!(
                        block.rev > old.rev || *block == old,
                        "seed {seed}: changed without a new revision"
                    );
                }
            }
        }
        let _ = one.apply(exited());
        assert_eq!((one.phase(), one.interaction()), (Phase::Exited, None));
    }
}

#[test]
fn long_sessions_stay_fast() {
    const TOOLS: usize = 20_000;
    let mut s = session();
    start(&mut s, "go", 1);
    let ids: Vec<String> = (0..TOOLS).map(|n| format!("call_{n}")).collect();
    let mut events = Vec::new();
    for id in &ids {
        events.push(tool(id, "Run"));
    }
    for id in &ids {
        events.push(tool_status(id, "in_progress"));
        events.push(thought("x"));
        events.push(agent("y"));
        events.push(tool_status(id, "completed"));
    }
    let count = events.len();
    let begin = std::time::Instant::now();
    feed(&mut s, events);
    let took = begin.elapsed();
    assert_eq!(s.blocks().len(), 1 + 3 * TOOLS);
    // Any scan over the session would need billions of steps here.
    assert!(took.as_secs() < 5, "{count} events took {took:?}");
}

#[test]
fn cancelled_subagent_marks_only_unfinished_calls_failed() {
    let mut s = session();
    start(&mut s, "delegate", 1);
    let child = |id: &str| {
        update(json!({
            "sessionUpdate": "tool_call", "toolCallId": id, "title": "Read",
            "_meta": {"claudeCode":{"parentToolUseId":"worker"}}
        }))
    };
    feed(
        &mut s,
        [
            update(
                json!({"sessionUpdate":"tool_call","toolCallId":"worker","title":"Research",
            "_meta":{"claudeCode":{"toolName":"Agent"}}}),
            ),
            child("one"),
            child("two"),
            tool_status("one", "completed"),
            finished(1, "cancelled"),
        ],
    );
    let parent = tool_block(&s, "worker");
    assert!(parent.subagent);
    assert_eq!(parent.status, acp::ToolCallStatus::Failed);
    assert_eq!(
        parent.find("one").unwrap().status,
        acp::ToolCallStatus::Completed
    );
    assert_eq!(
        parent.find("two").unwrap().status,
        acp::ToolCallStatus::Failed
    );
}

#[test]
fn rejoined_running_turn_waits_for_the_host_before_sending_a_new_message() {
    let mut s = session();
    let status = |id: &str, task: Option<&str>| {
        AgentEvent::HostStatus(parse(json!({
            "sessionId":id,"activity":if task.is_some(){"running"}else{"idle"},
            "activeTaskId":task,"runtime":"live","generation":"gen","attachments":1,
            "background":false,"lastOutcome":"end_turn"
        })))
    };
    s.load_started(LoadId(1));
    feed(
        &mut s,
        [
            user("prior"),
            agent("working"),
            status(SESSION, Some("t1")),
            loaded(1, Ok(json!({}))),
        ],
    );
    assert_eq!(s.phase(), Phase::Running);
    assert!(s.submit("next".into()).is_empty());
    feed(&mut s, [status("other", None)]);
    assert_eq!(s.queue().len(), 1);
    assert_eq!(
        s.apply(status(SESSION, None)),
        vec![Effect::Prompt("next".into())]
    );
    s.prompt_sent(PromptId(5));
    feed(&mut s, [status(SESSION, None)]);
    assert_eq!(s.phase(), Phase::Running);
    feed(&mut s, [finished(5, "end_turn")]);
    assert_eq!(s.phase(), Phase::Idle);
}

#[test]
fn truncated_host_replay_is_visible_to_the_rejoining_user() {
    let mut s = session();
    s.load_started(LoadId(2));
    feed(
        &mut s,
        [
            agent("recent part"),
            loaded(
                2,
                Ok(json!({"_meta":{"com.subagent/historyTruncated":true}})),
            ),
        ],
    );
    assert!(
        outline(&s)
            .iter()
            .any(|line| line.contains("Earlier messages")),
        "{:?}",
        outline(&s)
    );
}

fn host_runtime(runtime: &str) -> AgentEvent {
    AgentEvent::HostStatus(parse(json!({
        "sessionId": SESSION, "runtime": runtime, "activity": "idle", "generation": "g",
        "attachments": 1, "background": false,
    })))
}

/// The user's text is never lost when the agent could not be brought back.
#[test]
fn an_unsent_message_returns_to_the_input_box() {
    for refused in [true, false] {
        let mut s = session();
        let _ = s.apply(host_runtime("interrupted"));
        assert_eq!(s.phase(), Phase::Idle);
        let _ = s.submit("go on".into());
        let id = PromptId(1);
        s.prompt_sent(id);
        let _ = s.apply(host_runtime("recovering"));
        assert_eq!(s.phase(), Phase::Running);
        let result = if refused {
            Err(AcpError {
                data: Some(json!({"reason": "providerUnavailable", "unsent": true})),
                ..AcpError::new(-32603, "Signed out. Your message was not sent.")
            })
        } else {
            let _ = s.cancel();
            Ok(parse(json!({"stopReason": "cancelled"})))
        };
        let effects = s.apply(AgentEvent::PromptFinished {
            session_id: acp::SessionId::new(SESSION),
            prompt_id: id,
            result,
        });
        assert_eq!(effects, [Effect::Return("go on".into())]);
        assert_eq!(s.phase(), Phase::Idle);
        let last = format!("{:?}", s.blocks().last().unwrap().kind);
        assert!(!last.contains("providerUnavailable"), "{last}");
    }
}

// --- Calls that the user stopped ---

#[test]
fn what_the_user_stopped_is_not_called_failed() {
    let mut s = session();
    start(&mut s, "a", 1);
    feed(
        &mut s,
        [
            tool("broken", "A"),
            tool_status("broken", "failed"),
            tool("told", "B"),
            tool("silent", "C"),
            tool("finished", "D"),
        ],
    );
    assert_eq!(s.cancel(), vec![Effect::Cancel]);
    // Real agents report the calls they stopped as failed.
    feed(
        &mut s,
        [
            tool_status("told", "failed"),
            tool_status("finished", "completed"),
            finished(1, "cancelled"),
        ],
    );
    let stopped = |id| tool_block(&s, id).stopped();
    assert!(!stopped("broken"), "it failed before");
    assert!(stopped("told"));
    assert!(stopped("silent"));
    assert!(!stopped("finished"));
}

#[test]
fn a_lost_agent_is_not_the_user_stopping_it() {
    let mut s = session();
    start(&mut s, "a", 1);
    feed(&mut s, [tool("open", "A"), exited()]);
    let call = tool_block(&s, "open");
    assert_eq!(call.status, acp::ToolCallStatus::Failed);
    assert!(!call.stopped());
}

/// Claude Code keeps the interruption as a message of the user, and its
/// adapter says of each call why it did not run.
#[test]
fn a_replayed_interruption_of_claude_is_told_as_one() {
    for marker in [
        "[Request interrupted by user]",
        "[Request interrupted by user for tool use]",
    ] {
        let mut s = session();
        s.load_started(LoadId(1));
        feed(
            &mut s,
            [
                user("go"),
                tool("told", "A"),
                update(
                    json!({"sessionUpdate": "tool_call_update", "toolCallId": "told",
                    "status": "failed",
                    "_meta": {"claudeCode": {"toolName": "Bash", "nonExecutionKind": "interrupted"}}}),
                ),
                tool("silent", "B"),
                user(marker),
                user("next"),
                loaded(1, Ok(json!({}))),
            ],
        );
        assert!(tool_block(&s, "told").stopped());
        assert!(tool_block(&s, "silent").stopped());
        let shown = outline(&s);
        assert_eq!(
            shown[3..],
            ["Info: Interrupted.", "user: next"],
            "{shown:?}"
        );
    }
}

#[test]
fn a_replayed_interruption_of_codex_is_told_as_one() {
    let mut s = session();
    s.load_started(LoadId(1));
    feed(
        &mut s,
        [
            user("go"),
            tool("c", "A"),
            update(
                json!({"sessionUpdate": "tool_call_update", "toolCallId": "c",
                "status": "failed", "_meta": {"com.subagent/tool": {"stopped": true}}}),
            ),
            update(json!({"sessionUpdate": "session_info_update",
                "_meta": {"com.subagent/turn": {"stopReason": "cancelled"}}})),
            loaded(1, Ok(json!({}))),
        ],
    );
    assert!(tool_block(&s, "c").stopped());
    assert_eq!(outline(&s)[2..], ["Info: Interrupted."]);
}

/// Only a replay speaks for the user like that.
#[test]
fn a_user_may_write_the_words_of_an_interruption() {
    let mut s = session();
    start(&mut s, "[Request interrupted by user]", 1);
    feed(&mut s, [user("[Request interrupted by user]")]);
    assert_eq!(outline(&s), ["user: [Request interrupted by user]"]);
}

/// The user said no: that was no failure of the agent.
#[test]
fn a_rejected_call_did_not_fail() {
    for (option, rejected) in [("no", true), ("yes", false)] {
        let mut s = session();
        start(&mut s, "a", 1);
        feed(&mut s, [tool("t", "Edit"), permission(7, "t")]);
        let option = acp::PermissionOptionId::new(option);
        assert_eq!(
            s.answer_permission(PendingRequestId(7), Some(&option))
                .len(),
            1
        );
        assert!(!tool_block(&s, "t").rejected(), "it has not ended yet");
        feed(&mut s, [tool_status("t", "failed")]);
        assert_eq!(tool_block(&s, "t").rejected(), rejected);
        assert!(!tool_block(&s, "t").stopped());
    }
}

/// Claude's adapter replays a refused call without the mark it had live: only
/// the words of the result tell it from a failure.
#[test]
fn a_rejection_that_claude_replays_without_its_mark_is_still_one() {
    let refused = "User refused permission to run tool";
    let cli =
        "The user doesn't want to proceed with this tool use. The tool use was rejected (eg. x";
    let claude = json!({"claudeCode": {"toolName": "Bash"}});
    for (meta, output, rejected) in [
        (&claude, json!(refused), true),
        (&claude, json!([{"type": "text", "text": cli}]), true),
        (&claude, json!(format!("Exit code 1\n{refused}")), false),
        (&json!({}), json!(refused), false),
    ] {
        let mut s = session();
        s.load_started(LoadId(1));
        feed(
            &mut s,
            [
                user("go"),
                tool("t", "ls"),
                update(
                    json!({"sessionUpdate": "tool_call_update", "toolCallId": "t",
                    "status": "failed", "rawOutput": output, "_meta": meta}),
                ),
                loaded(1, Ok(json!({}))),
            ],
        );
        assert_eq!(tool_block(&s, "t").rejected(), rejected, "{output}");
    }
}

#[test]
fn a_replayed_rejection_is_told_as_one() {
    for meta in [
        json!({"claudeCode": {"toolName": "Bash", "nonExecutionKind": "user-rejected"}}),
        json!({"com.subagent/tool": {"rejected": true}}),
    ] {
        let mut s = session();
        s.load_started(LoadId(1));
        feed(
            &mut s,
            [
                user("go"),
                tool("t", "A"),
                update(
                    json!({"sessionUpdate": "tool_call_update", "toolCallId": "t",
                    "status": "failed", "_meta": meta}),
                ),
                loaded(1, Ok(json!({}))),
            ],
        );
        assert!(tool_block(&s, "t").rejected());
    }
}

/// An interrupted checklist looked as if the agent were still at it.
#[test]
fn a_cancelled_turn_stops_its_checklist() {
    use sub_core::StepState::{Pending, Stopped};
    let mut s = session();
    start(&mut s, "a", 1);
    feed(&mut s, [plan(&["one", "two"])]);
    let states = |s: &Session| {
        s.steps()
            .unwrap()
            .iter()
            .map(|s| s.state)
            .collect::<Vec<_>>()
    };
    assert_eq!(states(&s), [Pending, Pending]);
    assert_eq!(s.cancel(), vec![Effect::Cancel]);
    feed(&mut s, [finished(1, "cancelled")]);
    assert_eq!(states(&s), [Stopped, Pending]);
}
