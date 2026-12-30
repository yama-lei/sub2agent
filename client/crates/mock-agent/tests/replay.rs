//! Plays every fixture through the real binary over stdio.

#![allow(clippy::expect_used, reason = "tests: failures should panic")]

mod common;

use std::collections::BTreeMap;
use std::path::Path;
use std::path::PathBuf;

use agent_client_protocol::v1::schema as acp;
use pretty_assertions::assert_eq;
use serde_json::Value;
use serde_json::json;

use common::MockAgent;
use common::is_tool_status;
use common::message_text;

fn fixture(name: &str) -> PathBuf {
    let dir = Path::new(env!("CARGO_MANIFEST_DIR")).join("fixtures");
    dir.join(format!("{name}.json"))
}

/// One turn of a scenario, in ACP JSON so that it is easy to look into.
struct Played {
    updates: Vec<Value>,
    text: String,
    stop: acp::StopReason,
    cwd: String,
}

impl Played {
    /// Each call as the client ends up seeing it, by id without the turn.
    fn calls(&self) -> BTreeMap<String, Value> {
        let mut calls: BTreeMap<String, Value> = BTreeMap::new();
        for update in &self.updates {
            let Some(id) = update["toolCallId"].as_str() else {
                continue;
            };
            let id = id.split_once('-').map_or(id, |(_, id)| id).to_string();
            if update["sessionUpdate"] == "tool_call" {
                let known = calls.insert(id, update.clone());
                assert!(known.is_none(), "announced twice: {update}");
                continue;
            }
            let call = calls.get_mut(&id).expect("an update of an announced call");
            for (key, value) in update.as_object().expect("object") {
                call[key] = value.clone();
            }
        }
        calls
    }
}

/// Plays one prompt; `cancel` once the update it matches has come.
async fn play(scenario: &Path, cancel: Option<fn(&acp::SessionUpdate) -> bool>) -> Played {
    let agent = MockAgent::replay(scenario);
    let cwd = agent.cwd().to_path_buf();
    let folder = cwd.display().to_string();
    agent
        .connect(async |mut conn| {
            let session_id = conn.start(&cwd).await;
            conn.until_commands().await;
            let response = conn.send_prompt(&session_id, "go");
            let mut updates = Vec::new();
            if let Some(ready) = cancel {
                updates = conn.collect_until(ready).await;
                conn.cx
                    .send_notification(acp::CancelNotification::new(session_id.clone()))?;
            }
            let stop = response.await?.stop_reason;
            updates.extend(conn.drain());
            assert!(!conn.has_pending_requests());
            Ok(Played {
                text: message_text(&updates),
                updates: updates
                    .iter()
                    .map(|update| serde_json::to_value(update).expect("json"))
                    .collect(),
                stop,
                cwd: folder,
            })
        })
        .await
}

fn text_of(call: &Value) -> &str {
    call["content"][0]["content"]["text"]
        .as_str()
        .expect("text content")
}

fn everything_runs(update: &acp::SessionUpdate) -> bool {
    message_text(std::slice::from_ref(update)).ends_with("running.")
}

fn server_is_up(update: &acp::SessionUpdate) -> bool {
    matches!(update, acp::SessionUpdate::ToolCallUpdate(call)
        if serde_json::to_string(call).is_ok_and(|json| json.contains("Watching src")))
}

#[tokio::test]
async fn every_fixture_plays_to_the_end() {
    let dir = Path::new(env!("CARGO_MANIFEST_DIR")).join("fixtures");
    let mut played = 0;
    for entry in std::fs::read_dir(dir).expect("fixtures") {
        let path = entry.expect("entry").path();
        if path.extension().is_none_or(|extension| extension != "json") {
            continue;
        }
        played += 1;
        // These ask; `the_questions_go_on_with_the_answers` and the screen
        // tests of `sub` play them.
        let asks = [
            "gallery-questions.json",
            "gallery-agy.json",
            "questions-keys.json",
        ];
        if asks.iter().any(|name| path.ends_with(name)) {
            continue;
        }
        let cancel: Option<fn(&acp::SessionUpdate) -> bool> =
            if path.ends_with("cancelled-call.json") {
                Some(server_is_up)
            } else if path.ends_with("gallery-running.json") {
                Some(everything_runs)
            } else {
                None
            };
        let cancelled = cancel.is_some();
        let turn = play(&path, cancel).await;
        let name = path.display();
        let stop = if cancelled {
            acp::StopReason::Cancelled
        } else {
            acp::StopReason::EndTurn
        };
        assert_eq!(turn.stop, stop, "{name}");
        assert!(!turn.text.is_empty(), "{name}");
        let calls = turn.calls();
        assert!(!calls.is_empty(), "{name}");
        for call in calls.values() {
            let status = call["status"].as_str().expect("status");
            assert!(matches!(status, "completed" | "failed"), "{name}: {call}");
        }
        let all = json!(turn.updates).to_string();
        assert!(!all.contains("{{"), "{name}: a placeholder is left");
    }
    assert_eq!(played, 18);
}

#[tokio::test]
async fn long_command_streams_whole_lines() {
    let turn = play(&fixture("long-command"), None).await;
    let outputs: Vec<&str> = turn
        .updates
        .iter()
        .filter(|update| update["status"] == "in_progress" && !update["content"].is_null())
        .map(text_of)
        .collect();
    assert!(outputs.len() > 5, "{} updates", outputs.len());
    for pair in outputs.windows(2) {
        assert!(pair[1].starts_with(pair[0]) && pair[0].ends_with('\n'));
    }
    let call = &turn.calls()["build"];
    assert_eq!(Some(&text_of(call)), outputs.last());
    assert_eq!(call["rawOutput"], json!({ "exit_code": 0 }));
}

#[tokio::test]
async fn failing_command_keeps_its_long_output() {
    let calls = play(&fixture("failing-command"), None).await.calls();
    let call = &calls["test"];
    assert_eq!(call["status"], "failed");
    let output = text_of(call);
    assert!(output.starts_with("```\nExit code 1\n"));
    assert!(output.lines().count() > 80);
}

#[tokio::test]
async fn edits_carry_diffs_in_the_session_folder() {
    let turn = play(&fixture("multi-file-edit"), None).await;
    let calls = turn.calls();
    let edit = &calls["crab"];
    assert_eq!(edit["content"][0]["type"], "diff");
    let path = edit["locations"][0]["path"].as_str().expect("path");
    assert!(path.starts_with(&turn.cwd), "{path}");
    assert!(
        calls["test"]["content"][0]
            .get("oldText")
            .is_none_or(Value::is_null)
    );
    assert_eq!(calls["patch"]["content"].as_array().map(Vec::len), Some(2));
    assert_eq!(calls["docs"]["status"], "failed");
}

#[tokio::test]
async fn subagent_calls_name_their_parent() {
    let turn = play(&fixture("subagent"), None).await;
    let parent = turn
        .updates
        .iter()
        .find(|update| update["_meta"]["claudeCode"]["toolName"] == "Agent")
        .expect("the subagent's call")["toolCallId"]
        .clone();
    let calls = turn.calls();
    for child in ["agent-read", "agent-grep", "agent-run"] {
        assert_eq!(
            calls[child]["_meta"]["claudeCode"]["parentToolUseId"],
            parent
        );
    }
    let chunks = turn.updates.iter().filter(|update| {
        update["sessionUpdate"] == "agent_message_chunk"
            && update["_meta"]["claudeCode"]["parentToolUseId"] == parent
    });
    assert_eq!(chunks.count(), 2);
}

#[tokio::test]
async fn plan_advances_to_the_end() {
    let turn = play(&fixture("plan"), None).await;
    let plans = turn.updates.iter().filter(|u| u["sessionUpdate"] == "plan");
    let done: Vec<usize> = plans
        .map(|plan| {
            let entries = plan["entries"].as_array().expect("entries").iter();
            entries.filter(|e| e["status"] == "completed").count()
        })
        .collect();
    assert_eq!(done, vec![0, 1, 2, 3, 4]);
}

#[tokio::test]
async fn cancelling_fails_only_the_open_calls() {
    let turn = play(&fixture("cancelled-call"), Some(server_is_up)).await;
    assert_eq!(turn.stop, acp::StopReason::Cancelled);
    let calls = turn.calls();
    assert_eq!(calls["config"]["status"], "completed");
    assert_eq!(calls["serve"]["status"], "failed");
    assert_eq!(calls["wait"]["status"], "failed");
    assert!(text_of(&calls["serve"]).contains("port 4173"));
}

/// Without the flag a cancelled turn just stops, as before.
#[tokio::test]
async fn open_calls_stay_open_by_default() {
    let mut scenario: Value =
        serde_json::from_slice(&std::fs::read(fixture("cancelled-call")).expect("read"))
            .expect("json");
    scenario["cancel_open_calls"] = false.into();
    let agent = MockAgent::new(Some(scenario));
    let path = agent.cwd().join("scenario.json");
    let calls = play(&path, Some(server_is_up)).await.calls();
    assert_eq!(calls["serve"]["status"], "in_progress");
}

#[tokio::test]
async fn a_fixture_plays_again_with_new_call_ids() {
    let agent = MockAgent::replay(&fixture("web-search"));
    let cwd = agent.cwd().to_path_buf();
    let ids = agent
        .connect(async |mut conn| {
            let session_id = conn.start(&cwd).await;
            let mut ids = Vec::new();
            for prompt in ["one", "two"] {
                conn.prompt(&session_id, prompt).await?;
                for update in conn.drain() {
                    if let acp::SessionUpdate::ToolCall(call) = update {
                        let id = call.tool_call_id.to_string();
                        assert!(!ids.contains(&id), "{id} is used twice");
                        ids.push(id);
                    }
                }
            }
            Ok(ids)
        })
        .await;
    assert_eq!(ids.len(), 4);
}

/// Pauses inside streamed output end with the turn, too.
#[tokio::test]
async fn cancelling_interrupts_streamed_output() {
    let agent = MockAgent::new(Some(json!({
        "cancel_open_calls": true,
        "turns": [{ "steps": [
            { "update": { "sessionUpdate": "tool_call", "toolCallId": "c1", "title": "Build" } },
            { "output": { "id": "c1", "text": "one\ntwo\n", "ms": 600_000 } },
        ] }],
    })));
    let cwd = agent.cwd().to_path_buf();
    agent
        .connect(async |mut conn| {
            let session_id = conn.start(&cwd).await;
            let response = conn.send_prompt(&session_id, "go");
            conn.wait_for(|update| matches!(update, acp::SessionUpdate::ToolCall(_)))
                .await;
            conn.cx
                .send_notification(acp::CancelNotification::new(session_id.clone()))?;
            conn.wait_for(is_tool_status("c1", acp::ToolCallStatus::Failed))
                .await;
            assert_eq!(response.await?.stop_reason, acp::StopReason::Cancelled);
            Ok(())
        })
        .await;
}

#[tokio::test]
async fn a_bad_speed_is_refused() {
    for speed in ["-1", "fast", "NaN"] {
        let output = MockAgent::new(None)
            .command()
            .args(["--speed", speed])
            .stderr(std::process::Stdio::piped())
            .output()
            .await
            .expect("run");
        assert_eq!(output.status.code(), Some(2), "{speed}");
        assert!(String::from_utf8_lossy(&output.stderr).contains("speed must be"));
    }
}

#[tokio::test]
async fn the_questions_go_on_with_the_answers() {
    let agent = MockAgent::replay(&fixture("gallery-questions"));
    let cwd = agent.cwd().to_path_buf();
    let text = agent
        .connect(async |mut conn| {
            let form = acp::ElicitationFormCapabilities::new();
            let caps = acp::ElicitationCapabilities::new().form(form);
            let caps = acp::ClientCapabilities::new().elicitation(caps);
            conn.initialize(caps).await;
            let session = conn.request(acp::NewSessionRequest::new(&cwd)).await?;
            let prompt = conn.send_prompt(&session.session_id, "go");
            for _ in 0..4 {
                let (_, responder) = conn.next_elicitation().await;
                let action = acp::ElicitationAction::Decline;
                responder.respond(acp::CreateElicitationResponse::new(action))?;
            }
            for _ in 0..2 {
                let (_, responder) = conn.next_permission().await;
                responder.respond(common::select("allow_once"))?;
            }
            prompt.await?;
            Ok(message_text(&conn.drain()))
        })
        .await;
    assert!(text.ends_with("Those were the questions."), "{text}");
}
