//! What the calls of different agents mean.

#![allow(clippy::expect_used, reason = "failures should panic")]

use acp_client::{AgentEvent, PendingRequestId, PromptId, schema as acp};
use pretty_assertions::assert_eq;
use serde_json::{Value, json};
use sub_core::{
    Activity, Answered, Asked, BlockKind, Edited, Group, Outcome, Run, Session, ToolCall,
};

const SESSION: &str = "s";

fn session() -> Session {
    let mut session = Session::new(acp::SessionId::new(SESSION));
    let _ = session.submit("go".into());
    session.prompt_sent(PromptId(1));
    session
}

fn send(session: &mut Session, update: Value) {
    let update = serde_json::from_value(json!({"sessionId": SESSION, "update": update}));
    let _ = session.apply(AgentEvent::SessionUpdate(update.expect("an update")));
}

fn call(update: Value) -> ToolCall {
    let mut session = session();
    let mut update = update;
    update["sessionUpdate"] = json!("tool_call");
    update["toolCallId"] = json!("t");
    send(&mut session, update);
    last(&session)
}

fn last(session: &Session) -> ToolCall {
    let last = session.blocks().iter().rev().find_map(|b| match &b.kind {
        BlockKind::Tool(call) => Some((**call).clone()),
        _ => None,
    });
    last.expect("a call")
}

fn text(text: &str) -> Value {
    json!([{"type": "content", "content": {"type": "text", "text": text}}])
}

#[test]
fn a_failed_command_tells_its_exit_code_in_every_dialect() {
    let failed = |output: &str| {
        Activity::Run(Run {
            command: "make".into(),
            output: output.into(),
            exit_code: Some(2),
        })
    };
    let claude = json!({"title": "make", "kind": "execute", "status": "failed",
        "rawInput": {"command": "make"}, "content": text("```\nExit code 2\nno rule\n```"),
        "_meta": {"claudeCode": {"toolName": "Bash"}}});
    assert_eq!(call(claude).activity(), failed("no rule"));
    let gate = json!({"title": "remote: Bash", "status": "failed",
        "rawInput": {"command": "make"}, "content": text("no rule\n[exit status 2]"),
        "_meta": {"claudeCode": {"toolName": "mcp__remote__Bash"}}});
    assert_eq!(call(gate).activity(), failed("no rule"));
    let codex = json!({"title": "make", "kind": "execute", "status": "failed",
        "content": text("no rule"),
        "_meta": {"com.subagent/tool": {"exitCode": 2, "durationMs": 1500}}});
    let codex = call(codex);
    assert_eq!(codex.activity(), failed("no rule"));
    assert_eq!(codex.time.elapsed(0), Some(1500));
    let raw = json!({"title": "make", "kind": "execute", "status": "failed",
        "rawInput": {"command": ["make"]}, "rawOutput": {"exit_code": 2, "output": "no rule"}});
    assert_eq!(call(raw).activity(), failed("no rule"));
}

#[test]
fn the_output_of_a_command_that_worked_is_left_alone() {
    let done = json!({"title": "cat log", "kind": "execute", "status": "completed",
        "content": text("Exit code 2\nis what the log says")});
    assert_eq!(
        call(done).activity(),
        Activity::Run(Run {
            command: "cat log".into(),
            output: "Exit code 2\nis what the log says".into(),
            exit_code: None,
        })
    );
}

#[test]
fn edits_through_the_gate_show_what_changes() {
    let edit = |name: &str, input: Value| {
        call(json!({"title": name, "rawInput": input,
            "_meta": {"claudeCode": {"toolName": format!("mcp__remote__{name}")}}}))
        .activity()
    };
    let one = |path: &str, old: Option<&str>, new: &str| Edited {
        path: path.into(),
        old: old.map(Into::into),
        new: new.into(),
        line: None,
    };
    assert_eq!(
        edit(
            "Edit",
            json!({"file_path": "a", "old_string": "x", "new_string": "y"})
        ),
        Activity::Edit(vec![one("a", Some("x"), "y")])
    );
    let written = Edited {
        line: Some(1),
        ..one("a", None, "y")
    };
    assert_eq!(
        edit("Write", json!({"file_path": "a", "content": "y"})),
        Activity::Edit(vec![written])
    );
    let patch = "*** Begin Patch\n*** Update File: a\n@@ fn\n same\n-x\n+y\n\
                 *** Add File: b\n+new\n*** Delete File: c\n*** End Patch";
    assert_eq!(
        edit("apply_patch", json!({"input": patch})),
        Activity::Edit(vec![
            one("a", Some("same\nx\n"), "same\ny\n"),
            Edited {
                line: Some(1),
                ..one("b", None, "new\n")
            },
            one("c", Some(""), ""),
        ])
    );
}

#[test]
fn an_unknown_tool_stays_whole() {
    let call = call(
        json!({"title": "weather: today", "rawInput": {"city": "Oslo"},
        "content": text("rain"), "_meta": {"claudeCode": {"toolName": "mcp__weather__today"}}}),
    );
    assert_eq!(call.activity(), Activity::Other);
    assert_eq!(call.output(), "rain");
    assert_eq!(call.name.as_deref(), Some("mcp__weather__today"));
}

#[test]
fn web_searches_name_each_site_once() {
    let call = call(
        json!({"title": "Search", "kind": "fetch", "status": "completed",
        "rawInput": {"query": "tides"},
        "content": text("A (https://www.a.example/x)\nB (https://b.example)\nhttps://a.example/y")}),
    );
    let Activity::Web(web) = call.activity() else {
        panic!("{call:?}");
    };
    assert_eq!((web.what.as_str(), web.search), ("tides", true));
    assert_eq!(web.sites, ["a.example", "b.example"]);
}

#[test]
fn calls_are_timed_by_the_ui_and_waiting_for_the_user_does_not_count() {
    let mut s = session();
    s.set_time(1000);
    send(
        &mut s,
        json!({"sessionUpdate": "tool_call", "toolCallId": "t", "title": "make"}),
    );
    assert_eq!(last(&s).time.elapsed(1500), Some(500));
    let request = json!({"sessionId": SESSION, "toolCall": {"toolCallId": "t"},
        "options": [{"optionId": "yes", "name": "Yes", "kind": "allow_once"}]});
    let _ = s.apply(AgentEvent::PermissionRequested {
        id: PendingRequestId(1),
        request: serde_json::from_value(request).expect("a request"),
    });
    s.set_time(60_000);
    let _ = s.answer_permission(
        PendingRequestId(1),
        Some(&acp::PermissionOptionId::new("yes")),
    );
    s.set_time(62_000);
    send(
        &mut s,
        json!({"sessionUpdate": "tool_call_update", "toolCallId": "t", "status": "completed"}),
    );
    assert_eq!(last(&s).time.elapsed(99_000), Some(2000));
    // Already over when it arrives, as in a replay: how long is not known.
    send(
        &mut s,
        json!({"sessionUpdate": "tool_call", "toolCallId": "u", "title": "x", "status": "completed"}),
    );
    assert_eq!(last(&s).time.elapsed(99_000), None);
}

#[test]
fn what_a_subagent_says_stays_with_its_call() {
    let mut s = session();
    let agent = |parent: &str| json!({"claudeCode": {"parentToolUseId": parent}});
    let say = |text: &str| {
        json!({"sessionUpdate": "agent_message_chunk", "_meta": agent("a"),
            "content": {"type": "text", "text": text}})
    };
    send(
        &mut s,
        json!({"sessionUpdate": "tool_call", "toolCallId": "a", "title": "Look around",
            "rawInput": {"prompt": "Look!", "subagent_type": "Explore"},
            "content": text("Look!"), "_meta": {"claudeCode": {"toolName": "Agent"}}}),
    );
    send(&mut s, say("I'll "));
    send(&mut s, say("look."));
    send(
        &mut s,
        json!({"sessionUpdate": "tool_call", "toolCallId": "b", "title": "Read x",
            "kind": "read", "_meta": agent("a")}),
    );
    send(&mut s, say("Found it."));
    let call = last(&s);
    let said: Vec<_> = call
        .said
        .iter()
        .map(|s| (s.after, s.text.as_str()))
        .collect();
    assert_eq!(said, [(0, "I'll look."), (1, "Found it.")]);
    assert_eq!(
        s.blocks().last().and_then(|b| b.group()),
        Some(Group::Agents)
    );
    assert_eq!(
        call.activity(),
        Activity::Agent {
            name: Some("Explore".into()),
            prompt: Some("Look!".into()),
            result: None,
        }
    );
}

fn ask(s: &mut Session, properties: Value, tool: Option<&str>) {
    let request = json!({"mode": "form", "message": "Which one?", "sessionId": SESSION,
        "toolCallId": tool, "requestedSchema": {"type": "object", "properties": properties}});
    let _ = s.apply(AgentEvent::ElicitationRequested {
        id: PendingRequestId(7),
        request: serde_json::from_value(request).expect("a question"),
    });
}

fn answer(s: &mut Session, content: Value) {
    let content: std::collections::BTreeMap<String, acp::ElicitationContentValue> =
        serde_json::from_value(content).expect("answers");
    let action =
        acp::ElicitationAction::Accept(acp::ElicitationAcceptAction::new().content(content));
    let _ = s.answer_elicitation(
        PendingRequestId(7),
        acp::CreateElicitationResponse::new(action),
    );
}

#[test]
fn answers_stay_in_the_call_that_asked() {
    let mut s = session();
    send(
        &mut s,
        json!({"sessionUpdate": "tool_call", "toolCallId": "q", "title": "Which one?",
            "_meta": {"claudeCode": {"toolName": "AskUserQuestion"}}}),
    );
    ask(
        &mut s,
        json!({
            "question_10": {"type": "string", "title": "Last", "description": "The last?"},
            "question_2": {"type": "string", "title": "Db", "description": "Which db?",
                "oneOf": [{"const": "pg", "title": "Postgres"}]},
            "question_2_custom": {"type": "string", "title": "Other"},
        }),
        Some("q"),
    );
    answer(
        &mut s,
        json!({"question_2": "pg", "question_2_custom": "v17", "question_10": "secret"}),
    );
    let row = |question: &str, answer: &str| Answered {
        question: question.into(),
        answer: Some(answer.into()),
    };
    assert_eq!(
        last(&s).asked,
        Some(Asked {
            outcome: Outcome::Answered,
            answers: vec![
                row("Which db?", "Postgres, v17"),
                row("The last?", "(filled in)")
            ],
        })
    );
    assert!(matches!(last(&s).activity(), Activity::Ask(_)));
}

#[test]
fn an_answer_without_a_call_is_a_block_of_its_own() {
    let mut s = session();
    ask(&mut s, json!({"ok": {"type": "boolean"}}), None);
    answer(&mut s, json!({"ok": true}));
    let Some(BlockKind::Asked(asked)) = s.blocks().last().map(|b| &b.kind) else {
        panic!("{:?}", s.blocks());
    };
    assert_eq!(asked.answers[0].question, "Which one?");
    assert_eq!(asked.answers[0].answer.as_deref(), Some("Yes"));
}
