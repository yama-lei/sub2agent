//! A session whose agent is gone stays open: the next message brings the
//! agent back with its own history (spec §13.16, layer 2).
#![cfg(unix)]
#![allow(clippy::expect_used, clippy::unwrap_used)]

mod common;

use std::path::PathBuf;
use std::time::Duration;

use common::{Client, Fixture, Running, fast, prompt_params, wait_for};
use serde_json::{Value, json};
use sub_wire::config::ClientConfig;

const HOLD: &str = "work";

/// Finishes one tool call, leaves another open and then waits.
fn turns() -> Value {
    json!({ "turns": [
        { "match": HOLD, "steps": [
            { "text": "working" },
            { "update": { "sessionUpdate": "tool_call", "toolCallId": "a", "title": "Read notes", "status": "completed" } },
            { "update": { "sessionUpdate": "tool_call", "toolCallId": "b", "title": "Write output", "status": "in_progress" } },
            { "wait_for_cancel": true },
        ] },
        { "match": "", "steps": [{ "text": "echo:{{prompt}}" }] },
    ] })
}

/// A mock agent that notes its pid. While `gate` holds a text, a new agent
/// answers its first request with that JSON-RPC error instead.
struct Agent {
    pid: PathBuf,
    gate: PathBuf,
    starts: PathBuf,
}

impl Agent {
    fn wrap(f: &Fixture, scenario: Value) -> (ClientConfig, Self) {
        let mut cfg = f.mock_config(scenario);
        let agent = Self {
            pid: f.dir.path().join("agent.pid"),
            gate: f.dir.path().join("gate"),
            starts: f.dir.path().join("starts"),
        };
        let program = cfg.local.agents[0].command.join("' '");
        // The refusal answers the session request, as a worker without a
        // server does: initialize works, session/load does not.
        let script = format!(
            r#"echo $$ > '{pid}'; echo x >> '{starts}'
gate=$(cat '{gate}' 2>/dev/null)
if [ "$gate" = silent ]; then exec sleep 60; fi
if [ -n "$gate" ]; then
  id() {{ sed -E 's/.*"id":([0-9]+).*/\1/'; }}
  read -r line; printf '{{"jsonrpc":"2.0","id":%s,"result":{{"protocolVersion":1,"agentCapabilities":{{"loadSession":true}}}}}}\n' "$(echo "$line" | id)"
  read -r line; printf '{{"jsonrpc":"2.0","id":%s,"error":%s}}\n' "$(echo "$line" | id)" "$gate"
  exec sleep 60
fi
exec '{program}'"#,
            pid = agent.pid.display(),
            starts = agent.starts.display(),
            gate = agent.gate.display(),
        );
        cfg.local.agents[0].command = vec!["/bin/sh".into(), "-c".into(), script];
        (cfg, agent)
    }

    fn kill(&self) {
        let pid = std::fs::read_to_string(&self.pid).expect("pid");
        let killed = std::process::Command::new("kill")
            .args(["-9", pid.trim()])
            .status()
            .expect("kill");
        assert!(killed.success());
    }

    fn refuse(&self, error: Value) {
        std::fs::write(&self.gate, error.to_string()).expect("gate");
    }

    fn unreachable(&self) {
        self.refuse(
            json!({ "code": -32603, "message": "cannot reach the server",
            "data": { "reason": "serverUnreachable" } }),
        );
    }

    fn open(&self) {
        std::fs::write(&self.gate, "").expect("gate");
    }

    fn starts(&self) -> usize {
        std::fs::read_to_string(&self.starts)
            .map(|s| s.lines().count())
            .unwrap_or_default()
    }
}

fn setup(scenario: Value) -> (Fixture, Running, Agent, Client, String) {
    let f = Fixture::new();
    let (cfg, agent) = Agent::wrap(&f, scenario);
    let r = Running::start(&f.paths, "1.0", cfg, fast());
    let mut c = Client::dial(&f.paths, "1.0", "");
    c.init(true);
    let sid = c.new_session(&f.ws);
    (f, r, agent, c, sid)
}

fn status(c: &mut Client, sid: &str) -> Value {
    c.ok("_com.subagent/session/status", json!({ "sessionId": sid }))
}

fn runtime(c: &mut Client, sid: &str, want: &str) {
    wait_for(want, || status(c, sid)["runtime"] == want);
}

fn message(e: &Value) -> &str {
    e["message"].as_str().unwrap_or_default()
}

/// Every text the client was sent since it last looked.
fn texts(c: &mut Client) -> String {
    c.gets_within(Duration::from_millis(300), |_| false);
    c.seen
        .drain(..)
        .filter_map(|v| {
            v["params"]["update"]["content"]["text"]
                .as_str()
                .map(String::from)
        })
        .collect::<Vec<_>>()
        .join("|")
}

fn interrupt_turn(agent: &Agent, c: &mut Client, sid: &str) -> Value {
    let p = c.send_prompt(sid, HOLD);
    assert!(c.gets_within(common::STEP, |v| {
        v["params"]["update"]["toolCallId"] == "b"
    }));
    agent.kill();
    c.reply(p).expect_err("the turn survived its agent")
}

#[test]
fn a_lost_agent_leaves_the_session_open_and_the_next_message_resumes_it() {
    let (_f, _r, agent, mut c, sid) = setup(turns());
    c.prompt(&sid, "first");
    let e = interrupt_turn(&agent, &mut c, &sid);
    // The user learns what finished and what may be half done.
    assert_eq!(e["data"]["reason"], "interrupted", "{e}");
    assert!(message(&e).contains("1 tool call finished"), "{e}");
    assert!(message(&e).contains("Write output"), "{e}");
    assert!(!message(&e).contains("Read notes"), "{e}");
    let st = status(&mut c, &sid);
    assert_eq!(st["runtime"], "interrupted");
    assert_eq!(st["lastOutcome"], "interrupted");
    assert_eq!(agent.starts(), 1, "nothing restarts without a message");
    texts(&mut c);

    c.prompt(&sid, "again");
    let seen = texts(&mut c).replace('|', "");
    // The agent was told first; neither the note nor old output is shown.
    assert!(seen.contains("echo:Note from sub2agent"), "{seen}");
    assert!(seen.contains("run in part: Write output"), "{seen}");
    assert!(seen.starts_with("again"), "{seen}");
    assert!(
        !seen.contains("working") && !seen.contains("echo:first"),
        "{seen}"
    );
    assert_eq!(agent.starts(), 2);
    let st = status(&mut c, &sid);
    assert_eq!(st["runtime"], "live");
    assert_eq!(st["lastOutcome"], "end_turn");
}

#[test]
fn an_idle_session_survives_its_agent_too() {
    let (_f, _r, agent, mut c, sid) = setup(turns());
    c.prompt(&sid, "first");
    agent.kill();
    runtime(&mut c, &sid, "interrupted");
    c.prompt(&sid, "second");
    assert_eq!(status(&mut c, &sid)["runtime"], "live");
}

#[test]
fn a_message_waits_while_the_server_is_unreachable_and_is_sent_once() {
    let (f, _r, agent, mut c, sid) = setup(turns());
    c.prompt(&sid, "first");
    interrupt_turn(&agent, &mut c, &sid);
    agent.unreachable();
    let p = c.send_prompt(&sid, "later");
    wait_for("two attempts", || agent.starts() >= 3);
    let st = status(&mut c, &sid);
    assert_eq!(st["runtime"], "recovering");
    assert_eq!(st["queued"], 1);
    wait_for("the reason", || {
        status(&mut c, &sid)["waiting"]
            .as_str()
            .is_some_and(|w| w.contains("cannot reach the server"))
    });
    // A second terminal can join and sees the same state.
    let mut other = Client::dial(&f.paths, "1.0", "");
    other.init(true);
    other.ok(
        "session/load",
        json!({ "sessionId": sid, "cwd": f.ws, "mcpServers": [] }),
    );
    assert_eq!(status(&mut other, &sid)["runtime"], "recovering");
    agent.open();
    c.reply(p).expect("the waiting message");
    wait_for("one answer", || texts(&mut other).contains("later"));
    assert_eq!(status(&mut c, &sid)["runtime"], "live");
}

#[test]
fn a_waiting_message_can_be_withdrawn() {
    let (_f, _r, agent, mut c, sid) = setup(turns());
    c.prompt(&sid, "first");
    agent.unreachable();
    agent.kill();
    runtime(&mut c, &sid, "interrupted");
    let p = c.send_prompt(&sid, "never mind");
    runtime(&mut c, &sid, "recovering");
    c.notify("session/cancel", json!({ "sessionId": sid }));
    assert_eq!(c.reply(p).expect("cancelled")["stopReason"], "cancelled");
    runtime(&mut c, &sid, "interrupted");
    agent.open();
    // A start already under way may still count itself.
    std::thread::sleep(Duration::from_millis(300));
    let tried = agent.starts();
    std::thread::sleep(Duration::from_millis(600));
    assert_eq!(agent.starts(), tried, "retried without a message");
    c.prompt(&sid, "now");
    assert!(!texts(&mut c).contains("never mind"));
}

#[test]
fn withdrawing_gives_up_on_an_agent_that_never_answers() {
    let (_f, r, agent, mut c, sid) = setup(turns());
    c.prompt(&sid, "first");
    std::fs::write(&agent.gate, "silent").unwrap();
    agent.kill();
    runtime(&mut c, &sid, "interrupted");
    let p = c.send_prompt(&sid, "never mind");
    runtime(&mut c, &sid, "recovering");
    c.notify("session/cancel", json!({ "sessionId": sid }));
    assert_eq!(c.reply(p).expect("cancelled")["stopReason"], "cancelled");
    runtime(&mut c, &sid, "interrupted");
    agent.open();
    c.prompt(&sid, "now");
    assert_eq!(r.host.live_count(), 1);
}

#[test]
fn a_refused_resume_returns_the_message_with_the_reason() {
    let (_f, _r, agent, mut c, sid) = setup(turns());
    c.prompt(&sid, "first");
    agent.refuse(json!({ "code": -32000, "message": "signed out" }));
    agent.kill();
    runtime(&mut c, &sid, "interrupted");
    let e = c.err("session/prompt", prompt_params(&sid, "keep me"));
    assert_eq!(e["code"], -32000);
    assert_eq!(e["data"]["unsent"], true, "{e}");
    assert!(message(&e).contains("signed out"), "{e}");
    assert_eq!(status(&mut c, &sid)["runtime"], "interrupted");
    // Signing in again is enough: the session never went away.
    agent.open();
    c.prompt(&sid, "keep me");
}

#[test]
fn an_agent_without_native_resume_says_so() {
    let mut scenario = turns();
    scenario["capabilities"] = json!({ "load_session": false });
    let (_f, _r, agent, mut c, sid) = setup(scenario);
    c.prompt(&sid, "first");
    // Nobody is told to go on where that cannot work.
    let e = interrupt_turn(&agent, &mut c, &sid);
    assert!(message(&e).contains("Start a new conversation"), "{e}");
    let e = c.err("session/prompt", prompt_params(&sid, "go on"));
    assert_eq!(e["data"]["reason"], "historyUnavailable", "{e}");
    assert_eq!(e["data"]["unsent"], true);
    assert!(message(&e).contains("new conversation"), "{e}");
}

#[test]
fn a_waiting_message_is_never_sent_without_a_terminal() {
    let (f, _r, agent, mut c, sid) = setup(turns());
    c.prompt(&sid, "first");
    agent.unreachable();
    agent.kill();
    runtime(&mut c, &sid, "interrupted");
    c.send_prompt(&sid, "alone");
    runtime(&mut c, &sid, "recovering");
    c.hang_up();
    agent.open();
    let mut other = Client::dial(&f.paths, "1.0", "");
    other.init(true);
    wait_for("the session to unload", || {
        status(&mut other, &sid)["runtime"] == "unloaded"
    });
    let state = std::fs::read_dir(f.dir.path().join("mock-state")).unwrap();
    for file in state.flatten() {
        if let Ok(text) = std::fs::read_to_string(file.path()) {
            assert!(!text.contains("alone"), "{text}");
        }
    }
}

fn model(values: &[&str]) -> Value {
    let options: Vec<_> = values
        .iter()
        .map(|v| json!({ "value": v, "name": v }))
        .collect();
    json!([{ "id": "model", "name": "Model", "type": "select",
             "currentValue": values[0], "options": options }])
}

#[test]
fn a_setting_that_is_gone_returns_the_message_once() {
    let mut scenario = turns();
    scenario["config_options"] = model(&["small", "large"]);
    let (f, _r, agent, mut c, sid) = setup(scenario.clone());
    c.ok(
        "session/set_config_option",
        json!({ "sessionId": sid, "configId": "model", "value": "large" }),
    );
    c.prompt(&sid, "first");
    scenario["config_options"] = model(&["small", "tiny"]);
    f.mock_config(scenario);
    agent.kill();
    runtime(&mut c, &sid, "interrupted");
    let e = c.err("session/prompt", prompt_params(&sid, "second"));
    assert_eq!(e["data"]["unsent"], true, "{e}");
    assert!(message(&e).contains("Model"), "{e}");
    assert_eq!(status(&mut c, &sid)["runtime"], "live");
    c.prompt(&sid, "second");
}

#[test]
fn a_resumed_agent_gets_the_users_options_back() {
    let mut scenario = turns();
    scenario["config_options"] = model(&["small", "large"]);
    let (_f, _r, agent, mut c, sid) = setup(scenario);
    c.ok(
        "session/set_config_option",
        json!({ "sessionId": sid, "configId": "model", "value": "large" }),
    );
    c.prompt(&sid, "first");
    agent.kill();
    runtime(&mut c, &sid, "interrupted");
    c.prompt(&sid, "second");
    c.gets_within(Duration::from_millis(300), |_| false);
    let last = c
        .seen
        .iter()
        .rev()
        .find(|v| v["params"]["update"]["sessionUpdate"] == "config_option_update")
        .expect("the options after the restart");
    assert_eq!(
        last["params"]["update"]["configOptions"][0]["currentValue"],
        "large"
    );
}
