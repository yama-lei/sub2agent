//! opencode behind a real Host: a process that speaks ACP and serves HTTP.
//! It is `crates/mock-agent/examples/mock-opencode.rs`.

// clippy.toml allows these in test functions only, not in their helpers.
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod common;

use common::{Client, Fixture, Running, build, fast, is_request};
use serde_json::{Value, json};
use sub_wire::config::{ClientConfig, LocalAgent};

struct Open {
    client: Client,
    session: String,
    _host: Running,
    _fixture: Fixture,
}

impl Open {
    fn new(forms: bool) -> Self {
        let fixture = Fixture::new();
        let agent = build(&["-p", "sub-mock-agent", "--example", "mock-opencode"]);
        let mut cfg = ClientConfig::default();
        cfg.local.agents.push(LocalAgent {
            id: "oc".into(),
            name: "oc".into(),
            command: vec![agent.display().to_string(), "acp".into()],
            translate: "opencode".into(),
            ..LocalAgent::default()
        });
        let host = Running::start(&fixture.paths, "1", cfg, fast());
        let mut client = Client::dial(&fixture.paths, "1", "local:oc");
        let mut caps = json!({ "_meta": { "com.subagent/session": { "version": 1 } } });
        if forms {
            caps["elicitation"] = json!({ "form": {} });
        }
        client.ok(
            "initialize",
            json!({ "protocolVersion": 1, "clientCapabilities": caps }),
        );
        let session = client.new_session(&fixture.ws);
        Self {
            client,
            session,
            _host: host,
            _fixture: fixture,
        }
    }

    /// Sends a prompt; returns what the agent said and the result.
    fn say(&mut self, text: &str) -> (String, Value) {
        let id = self.client.send_prompt(&self.session, text);
        let result = self.client.reply(id).expect("prompt");
        (self.client.text(), result)
    }
}

#[test]
fn undo_and_redo_walk_through_the_messages() {
    let mut o = Open::new(true);
    assert_eq!(o.say("/undo").0, "There is nothing to undo.");
    assert_eq!(o.say("one").0, "msg_0:one");
    o.say("two");
    let (said, result) = o.say("/undo");
    assert!(said.contains("2 files are back"), "{said}");
    assert_eq!(result["_meta"]["com.subagent/draft"], "two");
    assert_eq!(result["stopReason"], "end_turn");
    assert_eq!(o.say("/undo").1["_meta"]["com.subagent/draft"], "one");
    assert_eq!(o.say("/undo").0, "There is nothing to undo.");
    assert!(o.say("/redo").0.starts_with("Brought back one message"));
    assert!(o.say("/redo").0.starts_with("Everything is back"));
    assert_eq!(o.say("/redo").0, "There is nothing to redo.");
}

/// opencode ends the turn without a word when it does not know a command,
/// also for a text that only looks like one.
#[test]
fn a_text_that_starts_with_a_slash_is_not_dropped() {
    let mut o = Open::new(true);
    o.client.take("commands", |v| {
        v["params"]["update"]["sessionUpdate"] == "available_commands_update"
    });
    let (said, _) = o.say("/etc/hosts is broken");
    assert!(said.ends_with("/etc/hosts is broken"), "{said}");
    assert_eq!(o.say("/review").0, "msg_1:/review");
    assert!(o.say("/themes").0.contains("own terminal UI"));
    let (said, _) = o.say("/mcps");
    assert_eq!(said, "- `docs`: connected\n- `web`: failed (no route)");
    let id = o.client.send_prompt(&o.session, "/share");
    let error = o.client.reply(id).expect_err("no such endpoint");
    assert_eq!(error["message"], "opencode: no such thing");
}

/// The ACP side of opencode drops what a subagent asks, and the turn hangs.
#[test]
fn a_subagents_permission_request_reaches_the_user() {
    for (option, reply) in [("once", "once"), ("reject", "reject")] {
        let mut o = Open::new(true);
        let id = o.client.send_prompt(&o.session, "subagent");
        let ask = o.client.take("permission", |v| {
            is_request(v, "session/request_permission")
        });
        assert_eq!(ask["params"]["sessionId"], o.session.as_str());
        assert_eq!(ask["params"]["toolCall"]["title"], "Subagent: bash ls");
        o.client.answer(
            &ask["id"],
            json!({ "outcome": { "outcome": "selected", "optionId": option } }),
        );
        o.client.reply(id).expect("prompt");
        let want = format!("permission:{}", json!({ "reply": reply }));
        assert_eq!(o.client.text(), want);
    }
}

#[test]
fn a_question_reaches_the_user() {
    let mut o = Open::new(true);
    let id = o.client.send_prompt(&o.session, "question");
    let ask = o
        .client
        .take("question", |v| is_request(v, "elicitation/create"));
    let fields = &ask["params"]["requestedSchema"]["properties"];
    assert_eq!(fields["question_0"]["oneOf"][1]["const"], "B");
    let content = json!({ "question_0": "B" });
    o.client.answer(
        &ask["id"],
        json!({ "action": "accept", "content": content }),
    );
    o.client.reply(id).expect("prompt");
    assert_eq!(o.client.text(), r#"question:{"answers":[["B"]]}"#);

    let id = o.client.send_prompt(&o.session, "question");
    let ask = o
        .client
        .take("question", |v| is_request(v, "elicitation/create"));
    o.client.answer(&ask["id"], json!({ "action": "decline" }));
    o.client.reply(id).expect("prompt");
    assert_eq!(o.client.text(), r#"question:"rejected""#);
}

#[test]
fn a_client_without_forms_lets_the_agent_ask_in_words() {
    let mut o = Open::new(false);
    let (said, _) = o.say("question");
    assert!(said.contains("Ask in your reply"), "{said}");
}
