//! What Antigravity's `agy acp` sends for its checklist and its questions.

#![allow(clippy::expect_used, clippy::panic, reason = "failures should panic")]

use acp_client::{AgentEvent, PendingRequestId, schema as acp};
use pretty_assertions::assert_eq;
use serde_json::{Value, json};
use sub_core::{Activity, BlockKind, Outcome, Session, StepState};

const SESSION: &str = "s";

fn session() -> Session {
    Session::new(acp::SessionId::new(SESSION))
}

fn send(s: &mut Session, update: Value) {
    let update = json!({"sessionId": SESSION, "update": update});
    let update = serde_json::from_value(update).expect("update");
    let _ = s.apply(AgentEvent::SessionUpdate(update));
}

fn steps_call(s: &mut Session, id: &str, steps: Value) {
    send(
        s,
        json!({"sessionUpdate": "tool_call", "toolCallId": id, "title": "Run update_steps",
            "kind": "other", "status": "in_progress", "rawInput": {"steps": steps}}),
    );
}

fn finish(s: &mut Session, id: &str, status: &str) {
    send(
        s,
        json!({"sessionUpdate": "tool_call_update", "toolCallId": id, "status": status}),
    );
}

#[test]
fn update_steps_is_a_checklist_and_not_a_row_of_json() {
    let mut s = session();
    steps_call(
        &mut s,
        "a",
        json!([{"title": "Look", "status": "in_progress"}, {"title": "Build", "status": "pending"}]),
    );
    finish(&mut s, "a", "completed");
    steps_call(
        &mut s,
        "b",
        json!([{"title": "Look", "status": "done"}, {"title": "Build", "status": "in_progress"},
               {"title": "Docs", "status": "skipped"}, {"title": "Push", "status": "failed"}]),
    );
    finish(&mut s, "b", "completed");
    let [block] = s.blocks() else {
        panic!("one checklist: {:?}", s.blocks());
    };
    let BlockKind::Plan(steps) = &block.kind else {
        panic!("{block:?}");
    };
    use StepState::{Active, Done, Failed, Skipped};
    let states: Vec<_> = steps.iter().map(|step| step.state).collect();
    assert_eq!(states, [Done, Active, Skipped, Failed]);
    assert_eq!(steps[1].text, "Build");
    assert_eq!(s.steps(), Some(steps.as_slice()));
}

#[test]
fn a_failed_or_unknown_update_steps_is_not_hidden() {
    for (steps, status) in [
        (json!([{"title": "Look", "status": "pending"}]), "failed"),
        (
            json!([{"title": "Look", "status": "dreaming"}]),
            "completed",
        ),
        (json!("later"), "completed"),
    ] {
        let mut s = session();
        steps_call(&mut s, "a", steps);
        finish(&mut s, "a", status);
        let [block] = s.blocks() else {
            panic!("one row: {:?}", s.blocks());
        };
        let BlockKind::Tool(call) = &block.kind else {
            panic!("{block:?}");
        };
        assert!(call.finished() && call.raw_input.is_some());
    }
}

fn agy_form() -> Value {
    json!({
        "q0": {"type": "string", "title": "Which language?", "enum": ["(Recommended) Go", "Rust"]},
        "q0_other": {"type": "string", "title": "Other",
            "description": "Optional free-form answer to: Which language?"},
        "q1": {"type": "array", "title": "Which parts?",
            "items": {"type": "string", "enum": ["Client", "Server"]}},
        "q1_other": {"type": "string", "title": "Other"},
        "q10": {"type": "string", "title": "Last?", "enum": ["Yes", "No"]},
        "q2": {"type": "string", "title": "Third?", "enum": ["Yes", "No"]},
    })
}

fn ask(s: &mut Session, message: &str, properties: Value) {
    let request = json!({"mode": "form", "message": message, "sessionId": SESSION,
        "requestedSchema": {"type": "object", "properties": properties}});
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
fn the_other_field_belongs_to_its_question() {
    let mut s = session();
    ask(&mut s, "The agent has 4 questions.", agy_form());
    answer(
        &mut s,
        json!({"q0": "Rust", "q1": ["Client"], "q1_other": "Docs", "q10": "No"}),
    );
    let Some(BlockKind::Asked(asked)) = s.blocks().last().map(|b| &b.kind) else {
        panic!("{:?}", s.blocks());
    };
    let rows: Vec<_> = asked
        .answers
        .iter()
        .map(|row| (row.question.as_str(), row.answer.as_deref()))
        .collect();
    assert_eq!(
        rows,
        [
            ("Which language?", Some("Rust")),
            ("Which parts?", Some("Client, Docs")),
            ("Third?", None),
            ("Last?", Some("No")),
        ]
    );
}

#[test]
fn a_message_that_only_announces_a_question_is_not_the_question() {
    let mut s = session();
    let mut form = agy_form();
    form.as_object_mut()
        .expect("fields")
        .retain(|name, _| name.starts_with("q0"));
    ask(&mut s, "The agent has a question.", form);
    answer(&mut s, json!({"q0_other": "Zig"}));
    let Some(BlockKind::Asked(asked)) = s.blocks().last().map(|b| &b.kind) else {
        panic!("{:?}", s.blocks());
    };
    assert_eq!(asked.answers.len(), 1);
    assert_eq!(asked.answers[0].question, "Which language?");
    assert_eq!(asked.answers[0].answer.as_deref(), Some("Zig"));
}

#[test]
fn answers_go_into_the_open_ask_question_call() {
    let mut s = session();
    send(
        &mut s,
        json!({"sessionUpdate": "tool_call", "toolCallId": "q", "title": "Run ask_question",
            "status": "in_progress", "rawInput": {"questions": [
                {"question": "Which language?", "options": ["Go"], "is_multi_select": false}]}}),
    );
    let BlockKind::Tool(call) = &s.blocks()[0].kind else {
        panic!("{:?}", s.blocks());
    };
    assert_eq!(
        call.activity(),
        Activity::Ask(vec!["Which language?".into()])
    );
    ask(&mut s, "The agent has 4 questions.", agy_form());
    answer(&mut s, json!({"q0": "Rust"}));
    let [block] = s.blocks() else {
        panic!("one block: {:?}", s.blocks());
    };
    let BlockKind::Tool(call) = &block.kind else {
        panic!("{block:?}");
    };
    let asked = call.asked.as_ref().expect("answers");
    assert_eq!(asked.outcome, Outcome::Answered);
}
