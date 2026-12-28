use serde_json::{Value, json};

use super::*;

const S: &str = "ses_1";

fn msg(v: &Value) -> Msg {
    Msg::parse(v.to_string().as_bytes()).unwrap()
}

fn value(msg: &Msg) -> Value {
    serde_json::from_slice(&msg.encode()).unwrap()
}

fn opened() -> OpencodeBridge {
    let mut b = OpencodeBridge::default();
    let caps = json!({ "elicitation": { "form": {} } });
    b.from_client(msg(
        &json!({ "jsonrpc": "2.0", "id": 1, "method": "initialize",
        "params": { "protocolVersion": 1, "clientCapabilities": caps } }),
    ));
    let answer = json!({ "jsonrpc": "2.0", "id": 1, "result": {} });
    assert!(b.from_agent(answer.to_string().as_bytes()).unwrap().follow);
    b.from_client(msg(
        &json!({ "jsonrpc": "2.0", "id": 2, "method": "session/new",
        "params": { "cwd": "/a b/ü", "mcpServers": [] } }),
    ));
    let answer = json!({ "jsonrpc": "2.0", "id": 2, "result": { "sessionId": S } });
    let _ = b.from_agent(answer.to_string().as_bytes()).unwrap();
    b
}

fn update(b: &mut OpencodeBridge, update: Value) -> Vec<Value> {
    let line = json!({ "jsonrpc": "2.0", "method": "session/update",
        "params": { "sessionId": S, "update": update } });
    let out = b.from_agent(line.to_string().as_bytes()).unwrap();
    out.client
        .iter()
        .map(|m| value(m)["params"]["update"].clone())
        .collect()
}

fn prompt(b: &mut OpencodeBridge, text: &str) -> Out {
    b.from_client(msg(
        &json!({ "jsonrpc": "2.0", "id": 9, "method": "session/prompt",
        "params": { "sessionId": S, "prompt": [{ "type": "text", "text": text }] } }),
    ))
}

#[test]
fn commands_get_hints_and_those_of_opencodes_own_ui() {
    let mut b = opened();
    let commands = json!([
        { "name": "review", "description": "r" },
        { "name": "undo", "description": "mine" },
    ]);
    let got = update(
        &mut b,
        json!({ "sessionUpdate": "available_commands_update", "availableCommands": commands }),
    );
    let list = got[0]["availableCommands"].as_array().unwrap();
    let names: Vec<_> = list.iter().map(|c| c["name"].as_str().unwrap()).collect();
    assert_eq!(
        names,
        [
            "review", "undo", "redo", "compact", "share", "unshare", "mcps", "skills"
        ]
    );
    assert_eq!(list[0]["input"]["hint"], "[commit | branch | pr]");
    assert_eq!(list[1]["description"], "mine");
    // The user's own command of that name is opencode's to run.
    let out = prompt(&mut b, "/undo");
    assert!(out.http.is_empty());
    assert_eq!(value(&out.agent[0])["params"]["prompt"][0]["text"], "/undo");
}

#[test]
fn requests_name_the_folder_of_the_session() {
    let mut b = opened();
    let out = prompt(&mut b, "/unshare");
    assert_eq!(out.http[0].method, "DELETE");
    assert_eq!(
        out.http[0].path,
        "/session/ses_1/share?directory=%2Fa%20b%2F%C3%BC"
    );
    let out = prompt(&mut b, "/mcps connect my server/x");
    assert!(
        out.http[0]
            .path
            .starts_with("/mcp/my%20server%2Fx/connect?")
    );
}

#[test]
fn a_failed_request_fails_the_prompt() {
    let mut b = opened();
    let token = prompt(&mut b, "/undo").http[0].token;
    let out = b.answered(token, Err("gone".into()));
    assert_eq!(value(&out.client[0])["error"]["message"], "opencode: gone");
    assert!(b.answered(token, Ok(json!({}))).client.is_empty());
}

#[test]
fn undo_skips_what_opencode_wrote_itself() {
    let mut b = opened();
    let look = prompt(&mut b, "/undo").http[0].token;
    let find = b.answered(look, Ok(json!({}))).http[0].token;
    let messages = json!([
        { "info": { "id": "msg_1", "role": "user" }, "parts": [
            { "type": "text", "text": "file text", "synthetic": true },
            { "type": "text", "text": "\u{200b}/etc?" }] },
        { "info": { "id": "msg_2", "role": "assistant" }, "parts": [] },
        { "info": { "id": "msg_3", "role": "user" }, "parts": [
            { "type": "text", "text": "go on", "synthetic": true }] },
    ]);
    let out = b.answered(find, Ok(messages));
    assert_eq!(
        out.http[0].body.as_ref().unwrap(),
        &json!({ "messageID": "msg_1" })
    );
    let out = b.answered(out.http[0].token, Ok(json!({})));
    let done = value(out.client.last().unwrap());
    assert_eq!(done["result"]["_meta"][META_DRAFT], "/etc?");
}

#[test]
fn todos_are_the_plan_live_and_replayed() {
    let todos = json!([
        { "content": "a", "status": "completed", "priority": "high" },
        { "content": "b", "status": "cancelled", "priority": "low" },
    ]);
    for title in ["todowrite", "1 todos"] {
        let mut b = opened();
        let call = json!({ "sessionUpdate": "tool_call", "toolCallId": "c", "title": title,
            "rawInput": { "todos": todos } });
        let want = json!([{ "content": "a", "status": "completed", "priority": "high" }]);
        let got = update(&mut b, call);
        assert_eq!(got.len(), 1);
        assert_eq!(got[0]["entries"], want);
        let end = json!({ "sessionUpdate": "tool_call_update", "toolCallId": "c",
            "rawOutput": { "metadata": { "todos": todos } } });
        assert!(update(&mut b, end).is_empty(), "unchanged");
    }
    let other = json!({ "sessionUpdate": "tool_call", "toolCallId": "d", "title": "bash" });
    assert_eq!(update(&mut opened(), other.clone()), [other]);
}

#[test]
fn only_a_clear_yes_allows_and_other_sessions_are_not_ours() {
    let mut b = opened();
    let asked = |session: &str| {
        json!({ "payload": { "type": "permission.asked", "properties": {
            "id": "per_1", "sessionID": session, "permission": "edit", "patterns": ["a"],
            "metadata": {} } } })
    };
    assert!(b.event(&asked(S)).client.is_empty(), "ACP asks that itself");
    assert!(b.event(&asked("ses_other")).client.is_empty());
    for (id, parent) in [("ses_2", S), ("ses_3", "ses_2")] {
        let info = json!({ "id": id, "parentID": parent });
        b.event(
            &json!({ "payload": { "type": "session.created", "properties": { "info": info } } }),
        );
    }
    for outcome in [
        json!({ "outcome": "cancelled" }),
        json!({ "outcome": "selected", "optionId": "sure" }),
        json!({}),
    ] {
        let ask = value(&b.event(&asked("ses_3")).client[0]);
        let answer = json!({ "jsonrpc": "2.0", "id": ask["id"], "result": { "outcome": outcome } });
        let out = b.from_client(msg(&answer));
        assert!(out.http[0].path.starts_with("/permission/per_1/reply?"));
        assert_eq!(out.http[0].body, Some(json!({ "reply": "reject" })));
    }
}

#[test]
fn an_ask_settled_elsewhere_is_withdrawn() {
    let mut b = opened();
    let asked = json!({ "payload": { "type": "question.asked", "properties": {
        "id": "que_1", "sessionID": S, "questions": [
            { "question": "q", "header": "h", "multiple": true, "options": [{ "label": "A" }] }] } } });
    let ask = value(&b.event(&asked).client[0]);
    let field = &ask["params"]["requestedSchema"]["properties"]["question_0"];
    assert_eq!(field["type"], "array");
    let gone = json!({ "payload": { "type": "question.rejected", "properties": {
        "sessionID": S, "requestID": "que_1" } } });
    let cancel = value(&b.event(&gone).client[0]);
    assert_eq!(cancel["method"], "$/cancel_request");
    assert_eq!(cancel["params"]["requestId"], ask["id"]);
}
