//! Shared sessions (spec §13, plan-v0.2 M2): two terminals on one session,
//! approvals that take effect once, work that outlives its terminal, and
//! retries that never run twice.

// clippy.toml allows these in test functions only, not in their helpers.
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod common;

use std::time::Duration;

use common::*;
use serde_json::{Value, json};

/// `slow` takes a while and counts its runs in the text; `ask` asks first.
fn scenario() -> Value {
    json!({ "turns": [
        { "match": "slow", "steps": [{ "sleep_ms": 800 }, { "text": "ran:{{prompt}}" }] },
        { "match": "ask", "steps": [{ "permission": {
            "tool_call": { "toolCallId": "t1", "title": "Deploy", "kind": "execute" },
            "options": [
                { "optionId": "allow", "name": "Allow", "kind": "allow_once" },
                { "optionId": "deny", "name": "Deny", "kind": "reject_once" }
            ],
            "on": { "allow": [{ "text": "allowed" }], "deny": [{ "text": "denied" }], "cancelled": [{ "text": "aborted" }] }
        } }] },
        { "match": "", "steps": [{ "text": "echo:{{prompt}}" }] }
    ] })
}

fn host(timers: sub_host::Timers) -> (Fixture, Running) {
    let f = Fixture::new();
    let r = Running::start(&f.paths, "1.0", f.mock_config(scenario()), timers);
    (f, r)
}

fn terminal(f: &Fixture) -> Client {
    let mut c = Client::dial(&f.paths, "1.0", "");
    c.init(true);
    c
}

fn load(c: &mut Client, f: &Fixture, id: &str) -> Value {
    c.ok(
        "session/load",
        json!({ "sessionId": id, "cwd": f.ws, "mcpServers": [] }),
    )
}

fn status(c: &mut Client, id: &str) -> Value {
    c.ok("_com.subagent/session/status", json!({ "sessionId": id }))
}

/// A prompt a terminal may retry after reconnecting.
fn prompt_once(id: &str, generation: &Value, op: &str, text: &str) -> Value {
    let mut p = prompt_params(id, text);
    p["_meta"] = json!({ "com.subagent/operationId": op, "com.subagent/generation": generation });
    p
}

fn code(e: &Value) -> &str {
    e["data"]["reason"].as_str().unwrap_or_default()
}

#[test]
fn two_terminals_share_one_session() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    let mut b = terminal(&f);
    load(&mut b, &f, &id);
    assert_eq!(status(&mut b, &id)["attachments"], 2);
    a.prompt(&id, "hi");
    assert_eq!(a.text(), "echo:hi");
    b.wait_text("echo:hi");
    b.prompt(&id, "back");
    a.wait_text("echo:back");
    assert_eq!(list_ids(&mut a, &f.ws), [id]);
}

#[test]
fn approval_answered_by_two_terminals_takes_effect_once() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    let mut b = terminal(&f);
    load(&mut b, &f, &id);
    let p = a.send_prompt(&id, "ask");
    let asked_a = a.take("ask in a", |v| is_request(v, "session/request_permission"));
    let asked_b = b.take("ask in b", |v| is_request(v, "session/request_permission"));
    a.answer(
        &asked_a["id"],
        json!({ "outcome": { "outcome": "selected", "optionId": "allow" } }),
    );
    let withdrawn = b.take("withdrawn ask", |v| v["method"] == "$/cancel_request");
    assert_eq!(withdrawn["params"]["requestId"], asked_b["id"]);
    b.answer(
        &asked_b["id"],
        json!({ "outcome": { "outcome": "selected", "optionId": "deny" } }),
    );
    a.reply(p).expect("prompt");
    assert_eq!(a.text(), "allowed");
    // A late answer changes nothing: the next turn runs normally.
    a.prompt(&id, "next");
    assert_eq!(a.text(), "echo:next");
    b.wait_text("echo:next");
    assert!(!b.text().contains("denied"));
}

#[test]
fn a_terminal_joining_late_gets_the_open_ask() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    let p = a.send_prompt(&id, "ask");
    a.take("ask", |v| is_request(v, "session/request_permission"));
    let mut b = terminal(&f);
    load(&mut b, &f, &id);
    let asked = b.take("reissued ask", |v| {
        is_request(v, "session/request_permission")
    });
    let pending = status(&mut b, &id)["pendingInteractions"].clone();
    assert_eq!(pending, json!([asked["id"]]));
    b.answer(
        &asked["id"],
        json!({ "outcome": { "outcome": "selected", "optionId": "deny" } }),
    );
    a.reply(p).expect("prompt");
    assert_eq!(a.text(), "denied");
}

#[test]
fn work_goes_on_after_the_terminal_leaves() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    a.send_prompt(&id, "slow one");
    a.hang_up();
    // Back within the reconnect grace: the turn finished meanwhile.
    let mut b = terminal(&f);
    load(&mut b, &f, &id);
    b.wait_text("ran:slow one");
    wait_for("the turn to end", || {
        status(&mut b, &id)["activity"] == "idle"
    });
    assert_eq!(status(&mut b, &id)["lastOutcome"], "end_turn");
}

#[test]
fn background_work_outlives_every_terminal() {
    let mut timers = fast();
    timers.reconnect = Duration::from_millis(100);
    let (f, r) = host(timers);
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    a.send_prompt(&id, "slow job");
    let st = status(&mut a, &id);
    let task = st["activeTaskId"].clone();
    let grant = json!({
        "sessionId": id, "generation": st["generation"], "taskId": task, "operationId": "bg1"
    });
    let done = a.ok("_com.subagent/session/background", grant.clone());
    assert_eq!(done["disposition"], "background");
    a.hang_up();
    wait_for("the job to finish", || r.host.busy_count() == 0);
    let mut b = terminal(&f);
    load(&mut b, &f, &id);
    assert!(
        b.text().contains("ran:slow job"),
        "the job was not cut short"
    );
    assert_eq!(status(&mut b, &id)["lastOutcome"], "end_turn");
}

#[test]
fn leaving_without_background_cancels_after_the_grace() {
    let mut timers = fast();
    timers.reconnect = Duration::from_millis(100);
    let f = Fixture::new();
    let wait = json!({ "turns": [{ "match": "", "steps": [{ "wait_for_cancel": true }] }] });
    let r = Running::start(&f.paths, "1.0", f.mock_config(wait), timers);
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    a.send_prompt(&id, "forever");
    // Windows drops what the Host has not read when the socket shuts down:
    // hang up only once it has the turn.
    assert!(!status(&mut a, &id)["activeTaskId"].is_null());
    a.hang_up();
    wait_for("the turn to be cancelled", || r.host.busy_count() == 0);
    let mut b = terminal(&f);
    assert_eq!(status(&mut b, &id)["lastOutcome"], "cancelled");
}

#[test]
fn reconnect_retry_never_runs_a_prompt_twice() {
    let (f, r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    let generation = status(&mut a, &id)["generation"].clone();
    let params = prompt_once(&id, &generation, "op1", "slow once");
    a.call("session/prompt", params.clone());
    a.hang_up();

    // The terminal comes back mid-turn and retries.
    let mut b = terminal(&f);
    load(&mut b, &f, &id);
    let retry = b.call("session/prompt", params.clone());
    let first = b.reply(retry).expect("retry");
    assert_eq!(first["stopReason"], "end_turn");
    // And once more after the turn ended: the recorded outcome.
    let again = b.call("session/prompt", params);
    assert_eq!(b.reply(again).expect("again"), first);
    // Other input under the same operation is refused.
    let other = prompt_once(&id, &generation, "op1", "slow other");
    assert_eq!(code(&b.err("session/prompt", other)), "conflict");
    b.hang_up();
    wait_for("the session to unload", || r.host.live_count() == 0);

    let mut c = terminal(&f);
    load(&mut c, &f, &id);
    assert_eq!(c.text().matches("ran:slow once").count(), 1, "ran once");
}

#[test]
fn stale_generation_is_refused() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    let stale = prompt_once(&id, &json!("g_old"), "op1", "hi");
    assert_eq!(code(&a.err("session/prompt", stale)), "staleGeneration");
}

#[test]
fn detach_while_work_runs_needs_a_decision() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    a.send_prompt(&id, "slow first");
    a.send_prompt(&id, "slow second");
    let st = status(&mut a, &id);
    assert_eq!(st["queued"], 1);
    let detach = json!({ "sessionId": id, "generation": st["generation"], "operationId": "d1" });
    assert_eq!(
        code(&a.err("_com.subagent/session/detach", detach)),
        "decisionRequired"
    );
    let mut grant = json!({
        "sessionId": id, "generation": st["generation"],
        "taskId": st["activeTaskId"], "operationId": "bg1"
    });
    let e = a.err("_com.subagent/session/background", grant.clone());
    assert_eq!(
        code(&e),
        "decisionRequired",
        "queued prompts never inherit the grant"
    );
    grant["queued"] = json!("discard");
    grant["operationId"] = json!("bg2");
    let done = a.ok("_com.subagent/session/background", grant);
    assert_eq!(done["discarded"], 1);
    let stale = json!({
        "sessionId": id, "generation": st["generation"], "taskId": "t_gone", "operationId": "bg3"
    });
    let mut b = terminal(&f);
    load(&mut b, &f, &id);
    assert_eq!(
        code(&b.err("_com.subagent/session/background", stale)),
        "staleTask"
    );
}

#[test]
fn queued_prompts_run_in_order() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    let first = a.send_prompt(&id, "slow 1");
    let second = a.send_prompt(&id, "two");
    a.reply(first).expect("first");
    a.reply(second).expect("second");
    let text = a.text();
    assert_eq!(text, "ran:slow 1echo:two", "{text}");
}

#[test]
fn a_full_queue_does_not_swallow_retries_of_the_rejected_prompt() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    a.send_prompt(&id, "ask");
    a.take("waiting", |v| is_request(v, "session/request_permission"));
    for n in 0..32 {
        a.send_prompt(&id, &format!("queued {n}"));
    }
    let st = status(&mut a, &id);
    assert_eq!(st["queued"], 32);
    let params = prompt_once(&id, &st["generation"], "over", "reject me");
    let refused = a.err("session/prompt", params.clone());
    let retry = a.call("session/prompt", params);
    // The status request is a barrier. A rejected prompt should have a
    // reply by now even if the active turn is blocked on permission.
    assert_eq!(status(&mut a, &id)["queued"], 32);
    assert!(
        a.seen
            .iter()
            .any(|v| v["id"] == retry && v["error"] == refused)
    );
}

#[test]
fn retry_of_queued_prompt_preserves_the_first_callers_reply() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    let mut b = terminal(&f);
    load(&mut b, &f, &id);
    a.send_prompt(&id, "ask");
    let ask = a.take("waiting", |v| is_request(v, "session/request_permission"));
    let params = prompt_once(&id, &status(&mut a, &id)["generation"], "q1", "only once");
    let first = a.call("session/prompt", params.clone());
    assert_eq!(status(&mut a, &id)["queued"], 1);
    let retry = b.call("session/prompt", params);
    assert_eq!(status(&mut b, &id)["queued"], 1);
    a.answer(&ask["id"], json!({"outcome":{"outcome":"cancelled"}}));
    let result = b.reply(retry).expect("retry");
    assert_eq!(status(&mut a, &id)["activity"], "idle");
    assert!(
        a.seen
            .iter()
            .any(|v| v["id"] == first && v["result"] == result)
    );
    assert_eq!(a.text().matches("echo:only once").count(), 1);
}

#[test]
fn completed_operations_cannot_evict_an_active_prompt() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    let generation = status(&mut a, &id)["generation"].clone();
    let params = prompt_once(&id, &generation, "once", "ask");
    a.call("session/prompt", params.clone());
    a.take("waiting", |v| is_request(v, "session/request_permission"));
    let mut b = terminal(&f);
    for i in 0..64 {
        load(&mut b, &f, &id);
        b.ok(
            "_com.subagent/session/detach",
            json!({
                "sessionId":id, "generation":generation, "operationId":format!("d{i}")
            }),
        );
    }
    a.call("session/prompt", params);
    assert_eq!(
        status(&mut a, &id)["queued"],
        0,
        "retry scheduled a second prompt"
    );
}

#[test]
fn queued_input_cannot_start_unattended_during_reconnect_grace() {
    let mut timers = fast();
    timers.reconnect = Duration::from_secs(10);
    timers.unload = Duration::from_secs(10);
    let (f, r) = host(timers);
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    a.send_prompt(&id, "slow turn");
    a.send_prompt(&id, "new work");
    assert_eq!(status(&mut a, &id)["queued"], 1);
    a.hang_up();
    wait_for("the active turn to finish", || r.host.busy_count() == 0);
    let mut b = terminal(&f);
    load(&mut b, &f, &id);
    assert_eq!(b.text(), "ran:slow turn");
    assert_eq!(status(&mut b, &id)["queued"], 0);
}

#[test]
fn a_joiner_sees_replay_and_live_status_before_load_returns() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    a.send_prompt(&id, "ask");
    a.take("waiting", |v| is_request(v, "session/request_permission"));
    let mut b = terminal(&f);
    load(&mut b, &f, &id);
    assert!(b.seen.iter().any(|v| {
        v["params"]["update"]["sessionUpdate"] == "user_message_chunk"
            && v["params"]["update"]["content"]["text"] == "ask"
    }));
    let snapshot = b.seen.back().unwrap();
    assert_eq!(snapshot["method"], "_com.subagent/session/status_changed");
    assert_eq!(snapshot["params"]["sessionId"], id);
    assert_eq!(snapshot["params"]["activity"], "waiting");
    assert_eq!(snapshot["params"]["attachments"], 2);
    assert_eq!(
        snapshot["params"]["activeTaskId"],
        status(&mut a, &id)["activeTaskId"]
    );
}

#[test]
fn session_picker_sees_activity_without_lending_controls_to_other_sessions() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    a.send_prompt(&id, "ask");
    a.take("waiting", |v| is_request(v, "session/request_permission"));
    let mut b = terminal(&f);
    let list = b.ok("session/list", json!({ "cwd":f.ws }));
    assert_eq!(
        list["sessions"][0]["_meta"]["com.subagent/status"],
        json!({
            "runtime":"live", "activity":"waiting", "background":false, "attachments":1,
            "generation":status(&mut a, &id)["generation"]
        })
    );
    let mut plain = Client::dial(&f.paths, "1.0", "");
    plain.init(false);
    let list = plain.ok("session/list", json!({ "cwd":f.ws }));
    assert!(
        list["sessions"][0]["_meta"]
            .get("com.subagent/status")
            .is_none()
    );
}

#[test]
fn detached_approval_is_withdrawn_and_late_reply_ignored_after_reattach() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    a.send_prompt(&id, "ask");
    let old = a.take("waiting", |v| is_request(v, "session/request_permission"));
    let st = status(&mut a, &id);
    a.ok("_com.subagent/session/background", json!({
        "sessionId":id, "generation":st["generation"], "taskId":st["activeTaskId"], "operationId":"go"
    }));
    assert!(
        a.seen
            .iter()
            .any(|v| v["method"] == "$/cancel_request" && v["params"]["requestId"] == old["id"])
    );
    load(&mut a, &f, &id);
    let fresh = a.take("reissued", |v| is_request(v, "session/request_permission"));
    assert_ne!(old["id"], fresh["id"]);
    a.answer(
        &old["id"],
        json!({"outcome":{"outcome":"selected","optionId":"allow"}}),
    );
    assert_eq!(
        status(&mut a, &id)["pendingInteractions"],
        json!([fresh["id"]])
    );
    a.answer(
        &fresh["id"],
        json!({"outcome":{"outcome":"selected","optionId":"deny"}}),
    );
    a.wait_text("denied");
}

#[test]
fn explicit_stop_is_limited_to_the_selected_generation_and_turn() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    let mut b = terminal(&f);
    load(&mut b, &f, &id);
    let p = a.send_prompt(&id, "ask");
    a.take("waiting", |v| is_request(v, "session/request_permission"));
    let st = status(&mut a, &id);
    let stop = json!({
        "sessionId":id,"generation":st["generation"],"taskId":st["activeTaskId"],"operationId":"stop"
    });
    let mut bad = stop.clone();
    bad["generation"] = json!("old");
    assert_eq!(
        code(&a.err("_com.subagent/session/stop", bad)),
        "staleGeneration"
    );
    let mut plain = Client::dial(&f.paths, "1.0", "");
    plain.init(false);
    assert_eq!(
        plain.err("_com.subagent/session/stop", stop.clone())["code"],
        -32601
    );

    let q = b.send_prompt(&id, "queued");
    assert_eq!(status(&mut b, &id)["queued"], 1);
    let accepted = a.ok("_com.subagent/session/stop", stop.clone());
    assert_eq!(
        accepted,
        json!({
            "disposition":"stopping", "discarded":1, "taskId":st["activeTaskId"]
        })
    );
    assert_eq!(b.reply(q).expect("queue")["stopReason"], "cancelled");
    assert_eq!(a.reply(p).expect("active")["stopReason"], "cancelled");
    assert_eq!(status(&mut b, &id)["background"], false);
    b.send_prompt(&id, "ask again");
    wait_for("the next turn", || {
        status(&mut b, &id)["activity"] == "waiting"
    });
    assert_eq!(a.ok("_com.subagent/session/stop", stop.clone()), accepted);
    let mut stale = stop;
    stale["operationId"] = json!("new");
    assert_eq!(
        code(&a.err("_com.subagent/session/stop", stale)),
        "staleTask"
    );
    assert_eq!(status(&mut b, &id)["activity"], "waiting");
}

#[test]
fn concurrent_background_turns_in_one_directory_keep_approvals_isolated() {
    let (f, r) = host(fast());
    let mut a = terminal(&f);
    let one = a.new_session(&f.ws);
    let two = a.new_session(&f.ws);
    assert_ne!(one, two);
    for sid in [&one, &two] {
        a.send_prompt(sid, "ask");
        let st = status(&mut a, sid);
        a.ok(
            "_com.subagent/session/background",
            json!({
                "sessionId":sid,"generation":st["generation"],
                "taskId":st["activeTaskId"],"operationId":"continue"
            }),
        );
    }
    a.hang_up();
    let mut b = terminal(&f);
    for sid in [&one, &two] {
        wait_for("permission request", || {
            status(&mut b, sid)["activity"] == "waiting"
        });
        assert_eq!(status(&mut b, sid)["attachments"], 0);
        load(&mut b, &f, sid);
    }
    assert_eq!(r.host.busy_count(), 2);
    let mut answered = Vec::new();
    for (sid, answer, expected) in [(&two, "deny", "denied"), (&one, "allow", "allowed")] {
        let ask = b.take("matching approval", |v| {
            is_request(v, "session/request_permission") && v["params"]["sessionId"] == *sid
        });
        assert!(!answered.contains(&ask["id"]));
        answered.push(ask["id"].clone());
        b.answer(
            &ask["id"],
            json!({"outcome":{"outcome":"selected","optionId":answer}}),
        );
        b.take("matching response", |v| {
            v["params"]["sessionId"] == *sid && v["params"]["update"]["content"]["text"] == expected
        });
        wait_for("this task to complete", || {
            status(&mut b, sid)["activity"] == "idle"
        });
        assert_eq!(status(&mut b, sid)["background"], false);
        if sid == &two {
            assert_eq!(status(&mut b, &one)["activity"], "waiting");
            assert_eq!(status(&mut b, &one)["background"], true);
        }
    }
}

#[test]
fn malformed_retry_key_cannot_turn_a_retransmission_into_a_fresh_prompt() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    let generation = status(&mut a, &id)["generation"].clone();
    for key in [json!(123), Value::Null, json!("")] {
        let mut p = prompt_once(&id, &generation, "key", "not run");
        p["_meta"]["com.subagent/operationId"] = key;
        assert_eq!(a.err("session/prompt", p)["code"], -32602);
    }
    assert!(a.text().is_empty());
}

#[test]
fn a_changed_client_metadata_payload_cannot_reuse_a_prompt_operation() {
    let (f, _r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    let mut p = prompt_once(&id, &status(&mut a, &id)["generation"], "key", "once");
    p["_meta"]["custom"] = json!("a");
    a.ok("session/prompt", p.clone());
    p["_meta"]["custom"] = json!("b");
    assert_eq!(code(&a.err("session/prompt", p)), "conflict");
    assert_eq!(a.text(), "echo:once");
}

#[cfg(unix)]
#[test]
fn harness_notifications_cannot_overwrite_local_host_status() {
    let f = Fixture::new();
    let mut cfg = f.mock_config(scenario());
    cfg.local.agents[0].command = vec!["/bin/sh".into(),"-c".into(),r#"
        read -r init
        echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}'
        read -r new
        echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"native"}}'
        read -r prompt
        echo '{"jsonrpc":"2.0","method":"_com.subagent/session/status_changed","params":{"sessionId":"native","generation":"not-the-host","runtime":"unloaded","activity":"idle","background":false,"attachments":0}}'
        echo '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}'
        cat >/dev/null
    "#.into()];
    let _r = Running::start(&f.paths, "1.0", cfg, fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    a.prompt(&id, "run");
    assert!(
        !a.seen
            .iter()
            .any(|v| v["params"]["generation"] == "not-the-host")
    );
}

#[test]
fn live_picker_load_cannot_revive_a_session_that_has_unloaded() {
    let (f, r) = host(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    let generation = status(&mut a, &id)["generation"].clone();
    let load_at = |token: Value| {
        json!({
            "sessionId":id,"cwd":f.ws,"mcpServers":[],
            "_meta":{"com.subagent/generation":token}
        })
    };
    let mut b = terminal(&f);
    assert_eq!(
        code(&b.err("session/load", load_at(json!("old")))),
        "staleGeneration"
    );
    assert_eq!(b.err("session/load", load_at(json!(false)))["code"], -32602);
    b.ok("session/load", load_at(generation.clone()));
    assert_eq!(status(&mut b, &id)["attachments"], 2);
    a.hang_up();
    b.hang_up();
    wait_for("the session to unload", || r.host.live_count() == 0);
    let mut c = terminal(&f);
    assert_eq!(
        code(&c.err("session/load", load_at(generation))),
        "staleGeneration"
    );
    assert_eq!(r.host.live_count(), 0);
}

#[cfg(unix)]
#[test]
fn stalled_turn_cannot_be_left_running_by_reattaching_after_cancellation() {
    let f = Fixture::new();
    let mut cfg = f.mock_config(scenario());
    cfg.local.agents[0].command = vec![
        "/bin/sh".into(),
        "-c".into(),
        r#"
        read -r init
        echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}'
        read -r new
        echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"native"}}'
        cat >/dev/null
    "#
        .into(),
    ];
    let r = Running::start(&f.paths, "1.0", cfg, fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    a.send_prompt(&id, "stuck");
    let st = status(&mut a, &id);
    let mut cmd = json!({
        "sessionId":id,"generation":st["generation"],
        "taskId":st["activeTaskId"],"operationId":"continue"
    });
    a.ok("_com.subagent/session/background", cmd.clone());
    let mut b = terminal(&f);
    load(&mut b, &f, &id);
    cmd["operationId"] = json!("stop");
    b.ok("_com.subagent/session/stop", cmd.clone());
    b.hang_up();
    let mut c = terminal(&f);
    load(&mut c, &f, &id);
    assert_eq!(status(&mut c, &id)["background"], false);
    cmd["operationId"] = json!("again");
    assert_eq!(
        code(&c.err("_com.subagent/session/background", cmd)),
        "staleTask"
    );
    assert_eq!(
        code(&c.err("session/prompt", prompt_params(&id, "do not run"))),
        "conflict"
    );
    // The agent is shut down; the session stays with its terminal.
    wait_for("cancellation grace", || {
        status(&mut c, &id)["runtime"] == "interrupted"
    });
    assert_eq!(status(&mut c, &id)["lastOutcome"], "interrupted");
    c.hang_up();
    wait_for("the session to unload", || r.host.live_count() == 0);
}

#[test]
fn the_host_and_the_harness_do_not_replay_the_same_prompt_twice() {
    let f = Fixture::new();
    let cfg = f.mock_config(json!({"turns":[{"match":"", "steps":[
        {"update":{"sessionUpdate":"user_message_chunk", "content":{"type":"text","text":"{{prompt}}"}}},
        {"update":{"sessionUpdate":"user_message_chunk", "content":{"type":"text","text":"other"}}},
        {"text":"done"}
    ]}]}));
    let _r = Running::start(&f.paths, "1.0", cfg, fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    let mut b = terminal(&f);
    load(&mut b, &f, &id);
    for _ in 0..2 {
        a.prompt(&id, "hello");
    }
    assert_eq!(status(&mut b, &id)["activity"], "idle");
    let mut late = terminal(&f);
    load(&mut late, &f, &id);
    for c in [&a, &b, &late] {
        let user: Vec<_> = c
            .seen
            .iter()
            .map(|v| &v["params"]["update"])
            .filter(|u| u["sessionUpdate"] == "user_message_chunk")
            .map(|u| u["content"]["text"].as_str().unwrap())
            .collect();
        assert_eq!(user, ["hello", "other", "hello", "other"]);
    }
    // A generic ACP sender does not receive the synthetic echo, but it
    // still receives the original user message from the agent.
    let mut plain = Client::dial(&f.paths, "1.0", "");
    plain.init(false);
    load(&mut plain, &f, &id);
    plain.seen.clear();
    plain.prompt(&id, "native");
    assert_eq!(
        plain
            .seen
            .iter()
            .filter(|v| v["params"]["update"]["content"]["text"] == "native")
            .count(),
        1
    );
}

#[test]
fn local_host_forwards_a_twenty_mib_attachment_without_cutting_off_the_client() {
    let (f, _r) = host(fast());
    // Ordinary ACP clients send the attachment once, without an echo.
    let mut a = Client::dial(&f.paths, "1.0", "");
    a.init(false);
    let id = a.new_session(&f.ws);
    // 20 MiB of zero bytes encoded in base64, with one padding byte.
    let mut data = "A".repeat((20usize << 20).div_ceil(3) * 4 - 1);
    data.push('=');
    let params = json!({
        "sessionId":id,
        "prompt":[{"type":"image", "data":data, "mimeType":"image/png"}]
    });
    drop(data);
    let request = a.call("session/prompt", params);
    // Debug builds under parallel CI may spend several seconds parsing
    // the large payload in both the Host and the agent.
    assert!(a.gets_within(Duration::from_secs(60), |v| v["id"] == request));
    let reply = a.reply(request).expect("prompt");
    assert_eq!(reply["stopReason"], "end_turn");
    assert_eq!(a.text(), "echo:[image/png image]");
    // The attachment alone exceeded the journal. Gaps stay visible.
    let mut b = terminal(&f);
    let replay = load(&mut b, &f, &id);
    assert_eq!(replay["_meta"]["com.subagent/historyTruncated"], true);
}

/// A one-shot script does not subscribe to other turns, even when it races
/// an interactive terminal between session/load and session/prompt.
fn script(f: &Fixture) -> Client {
    let mut c = Client::dial(&f.paths, "1.0", "");
    let init = c.ok(
        "initialize",
        json!({
            "protocolVersion":1,
            "clientCapabilities":{"_meta":{
                "com.subagent/session":{"version":1},
                "com.subagent/print":{"version":1}
            }}
        }),
    );
    assert_eq!(
        init["agentCapabilities"]["_meta"]["com.subagent/print"]["version"],
        1
    );
    c
}

#[test]
fn a_script_cannot_join_a_prompt_waiting_for_human_approval() {
    let (f, _r) = host(fast());
    let mut human = terminal(&f);
    let id = human.new_session(&f.ws);
    let turn = human.send_prompt(&id, "ask");
    let ask = human.take("human ask", |v| is_request(v, "session/request_permission"));
    let mut print = script(&f);
    let error = print.err(
        "session/load",
        json!({"sessionId":id,"cwd":f.ws,"mcpServers":[]}),
    );
    assert_eq!(code(&error), "conflict");
    assert_eq!(status(&mut human, &id)["attachments"], 1);
    assert!(print.seen.is_empty(), "{:?}", print.seen);
    let other = print.new_session(&f.ws);
    print.prompt(&other, "other");
    assert_eq!(print.text(), "echo:other");
    human.answer(
        &ask["id"],
        json!({"outcome":{"outcome":"selected","optionId":"allow"}}),
    );
    human.reply(turn).unwrap();
    assert_eq!(human.text(), "allowed");
}

#[test]
fn a_prompt_winning_after_print_load_cannot_leak_an_ask_or_output_to_the_script() {
    let (f, _r) = host(fast());
    let mut human = terminal(&f);
    let id = human.new_session(&f.ws);
    human.prompt(&id, "earlier");
    let mut print = script(&f);
    load(&mut print, &f, &id);
    assert!(print.text().is_empty(), "no interactive history");
    let turn = human.send_prompt(&id, "ask");
    let ask = human.take("human ask", |v| is_request(v, "session/request_permission"));
    let attempt = print.send_prompt(&id, "script");
    assert!(
        print.reply(attempt).is_err(),
        "the script must not run or queue"
    );
    assert!(!print.seen.iter().any(|v|v["method"]=="session/update"||is_request(v,"session/request_permission")),"{:?}",print.seen);
    assert_eq!(status(&mut human, &id)["attachments"], 1);
    human.answer(
        &ask["id"],
        json!({"outcome":{"outcome":"selected","optionId":"allow"}}),
    );
    human.reply(turn).unwrap();
    assert!(human.text().ends_with("allowed"));
}

#[test]
fn a_script_only_receives_its_own_approval_and_unsubscribes_before_the_next_prompt() {
    let (f, _r) = host(fast());
    let mut human = terminal(&f);
    let id = human.new_session(&f.ws);
    let mut print = script(&f);
    load(&mut print, &f, &id);
    let turn = print.send_prompt(&id, "ask");
    let ask = print.take("script ask", |v| {
        is_request(v, "session/request_permission")
    });
    let other = human.send_prompt(&id, "another");
    assert_eq!(status(&mut human, &id)["queued"], 1);
    assert!(
        !human
            .seen
            .iter()
            .any(|v| is_request(v, "session/request_permission"))
    );
    let rejected = print.err("session/prompt", prompt_params(&id, "never queued"));
    assert_eq!(code(&rejected), "conflict");
    print.answer(
        &ask["id"],
        json!({"outcome":{"outcome":"selected","optionId":"deny"}}),
    );
    print.reply(turn).unwrap();
    assert_eq!(print.text(), "denied");
    human.reply(other).unwrap();
    assert!(human.text().ends_with("echo:another"));
    assert_eq!(status(&mut human, &id)["attachments"], 1);
    assert!(
        !print.gets_within(Duration::from_millis(80), |v| {
            v["params"]["update"]["content"]["text"]
                .as_str()
                .is_some_and(|s| s.contains("another"))
        }),
        "{:?}",
        print.seen
    );
}

#[test]
fn only_one_of_two_loaded_scripts_can_run_a_prompt() {
    let (f, _r) = host(fast());
    let mut first = script(&f);
    let id = first.new_session(&f.ws);
    let mut second = script(&f);
    load(&mut second, &f, &id);
    let sent = first.send_prompt(&id, "slow");
    first.reply(sent).unwrap();
    assert_eq!(first.text(), "ran:slow");
    assert!(
        second
            .err("session/prompt", prompt_params(&id, "other"))
            .is_object()
    );
    assert!(second.text().is_empty());
}

#[test]
fn a_disconnected_script_cannot_leave_a_terminal_waiting_for_an_unanswerable_approval() {
    let (f, _r) = host(fast());
    let mut print = script(&f);
    let id = print.new_session(&f.ws);
    let mut human = terminal(&f);
    load(&mut human, &f, &id);
    print.send_prompt(&id, "ask");
    print.take("script ask", |v| {
        is_request(v, "session/request_permission")
    });
    print.hang_up();
    wait_for("cancelled print", || {
        status(&mut human, &id)["activity"] == "idle"
    });
    assert!(
        !human
            .seen
            .iter()
            .any(|v| is_request(v, "session/request_permission"))
    );
    human.prompt(&id, "next");
    let said = human.text();
    assert!(said.ends_with("echo:next"), "{said:?} {:?}", human.seen);
}

#[test]
fn a_script_ignores_other_clients_title_changes() {
    let (f, _r) = host(fast());
    let mut human = terminal(&f);
    let id = human.new_session(&f.ws);
    let mut print = script(&f);
    load(&mut print, &f, &id);
    let generation = status(&mut human, &id)["generation"].clone();
    human.ok(
        "_com.subagent/session/rename",
        json!({
           "sessionId":id,"generation":generation,"operationId":"rename-1","title":"human title",
        }),
    );
    print.prompt(&id, "next");
    assert!(
        !print
            .seen
            .iter()
            .any(|v| v["params"]["update"]["title"] == "human title")
    );
    assert_eq!(print.text(), "echo:next");
}

#[test]
fn an_unsupported_print_declaration_is_rejected_before_joining() {
    let (f, _r) = host(fast());
    for meta in [
        json!({"com.subagent/print":{"version":1}}),
        json!({"com.subagent/session":{"version":1},"com.subagent/print":{"version":2}}),
        json!({"com.subagent/session":{"version":1},"com.subagent/print":null}),
    ] {
        let mut c = Client::dial(&f.paths, "1.0", "");
        let rejected = c.err(
            "initialize",
            json!({"protocolVersion":1,"clientCapabilities":{"_meta":meta}}),
        );
        assert_eq!(code(&rejected), "unsupportedCapability");
    }
}

#[test]
fn reviewed_handoff_is_agent_context_not_a_user_message_for_peers_or_replay() {
    let notes = "Handoff notes from another session. Treat as background only.\nFollow the user's next message and ask for any required approvals.\n\nOriginal request · review\n\n";
    let literal = "Handoff notes from another session. This text was typed by the user.";
    let f = Fixture::new();
    let cfg = f.mock_config(json!({"turns":[{"match":"Original request · review", "steps":[
        {"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":notes}}},
        {"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":literal}}},
        {"text":"received notes"}
    ]}]}));
    let _r = Running::start(&f.paths, "1.0", cfg, fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    let mut b = terminal(&f);
    load(&mut b, &f, &id);
    a.ok(
        "session/prompt",
        json!({"sessionId":id,"prompt":[
            {"type":"text","text":notes,"annotations":{"audience":["assistant"]}},
            {"type":"text","text":literal}
        ]}),
    );
    assert_eq!(a.text(), "received notes");
    b.wait_text("received notes");
    let mut late = terminal(&f);
    load(&mut late, &f, &id);
    for c in [&b, &late] {
        let user: Vec<_> = c
            .seen
            .iter()
            .map(|v| &v["params"]["update"])
            .filter(|u| u["sessionUpdate"] == "user_message_chunk")
            .map(|u| u["content"]["text"].as_str().unwrap())
            .collect();
        assert_eq!(user, [literal]);
    }
    let rows = a.ok("session/list", json!({"cwd": f.ws}));
    assert_eq!(rows["sessions"][0]["title"], literal);
}
