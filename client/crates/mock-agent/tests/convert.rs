//! `sub-mock-agent convert` on made-up transcripts, and the replay of what
//! it writes.

#![allow(clippy::expect_used, reason = "tests: failures should panic")]

mod common;

use std::path::Path;
use std::path::PathBuf;
use std::process::Command;
use std::process::Output;

use agent_client_protocol::v1::schema as acp;
use pretty_assertions::assert_eq;
use serde_json::Value;
use serde_json::json;

use common::MockAgent;
use common::message_text;

const OLD_CWD: &str = "/made/up/pond";

fn convert(dir: &Path, args: &[&str]) -> Output {
    Command::new(env!("CARGO_BIN_EXE_sub-mock-agent"))
        .arg("convert")
        .args(args)
        .current_dir(dir)
        .output()
        .expect("run convert")
}

fn stderr(output: &Output) -> String {
    String::from_utf8_lossy(&output.stderr).into_owned()
}

fn write_lines(path: &Path, lines: &[Value]) {
    std::fs::create_dir_all(path.parent().expect("parent")).expect("dir");
    let text: String = lines.iter().map(|line| format!("{line}\n")).collect();
    std::fs::write(path, text).expect("write transcript");
}

fn at(second: u32) -> String {
    format!("2026-01-01T00:00:{second:02}.000Z")
}

fn claude(second: u32, kind: &str, content: Value) -> Value {
    json!({
        "type": kind, "uuid": format!("{kind}-{second}-{content}"), "timestamp": at(second),
        "cwd": OLD_CWD, "isSidechain": false, "message": { "role": kind, "content": content },
    })
}

fn with(mut line: Value, key: &str, value: Value) -> Value {
    line[key] = value;
    line
}

fn tool(id: &str, name: &str, input: Value) -> Value {
    json!([{ "type": "tool_use", "id": id, "name": name, "input": input }])
}

fn result(id: &str, content: &str, is_error: bool) -> Value {
    json!([{ "type": "tool_result", "tool_use_id": id, "content": content, "is_error": is_error }])
}

/// A Claude Code session of two turns with a subagent.
fn claude_transcript(dir: &Path) -> PathBuf {
    let path = dir.join("frog-session.jsonl");
    let file = format!("{OLD_CWD}/src/frog.js");
    let said = claude(
        2,
        "assistant",
        json!([{ "type": "text", "text": "Looking." }]),
    );
    write_lines(
        &path,
        &[
            json!({ "type": "mode", "mode": "normal" }),
            with(
                claude(0, "user", json!("hidden note")),
                "isMeta",
                true.into(),
            ),
            claude(1, "user", json!("Make the frog jump")),
            said.clone(),
            said, // repeated by a resumed session
            claude(
                3,
                "assistant",
                tool("t1", "Bash", json!({ "command": "ls /made/up/pond-old" })),
            ),
            claude(4, "user", result("t1", "Exit code 2\nno such folder", true)),
            claude(
                5,
                "assistant",
                tool(
                    "t2",
                    "Edit",
                    json!({
                        "file_path": file, "old_string": "sit()", "new_string": "jump()",
                    }),
                ),
            ),
            claude(6, "user", result("t2", "updated", false)),
            claude(
                7,
                "assistant",
                tool(
                    "t3",
                    "Agent",
                    json!({
                        "description": "Count the frogs", "prompt": "Count them",
                    }),
                ),
            ),
            claude(12, "user", result("t3", "Three frogs", false)),
            claude(
                13,
                "assistant",
                tool(
                    "t4",
                    "TodoWrite",
                    json!({
                        "todos": [{ "content": "Jump", "status": "in_progress", "activeForm": "Jumping" }],
                    }),
                ),
            ),
            claude(14, "user", result("t4", "ok", false)),
            with(
                claude(15, "user", json!("a task ended")),
                "origin",
                json!({ "kind": "task-notification" }),
            ),
            claude(
                16,
                "assistant",
                json!([{ "type": "text", "text": "Done." }]),
            ),
            claude(20, "user", json!([{ "type": "text", "text": "Serve it" }])),
            claude(
                21,
                "assistant",
                tool("t5", "Bash", json!({ "command": "serve" })),
            ),
            claude(
                59,
                "user",
                json!([{ "type": "text", "text": "[Request interrupted by user]" }]),
            ),
        ],
    );
    let agent = dir.join("frog-session/subagents/agent-1");
    let child = |line| with(line, "isSidechain", true.into());
    write_lines(
        &agent.with_extension("jsonl"),
        &[
            // A forked subagent starts with a copy of the conversation.
            child(claude(
                5,
                "assistant",
                tool("t1", "Bash", json!({ "command": "ls" })),
            )),
            child(claude(6, "user", result("t1", "copied", false))),
            child(claude(8, "user", json!("Count them"))),
            child(claude(
                9,
                "assistant",
                tool("c1", "Read", json!({ "file_path": file })),
            )),
            child(claude(10, "user", result("c1", "1\tfrog", false))),
            child(claude(
                11,
                "assistant",
                json!([{ "type": "text", "text": "Three" }]),
            )),
        ],
    );
    let meta = json!({ "toolUseId": "t3", "agentType": "Explore" });
    write_lines(&agent.with_extension("meta.json"), &[meta]);
    path
}

fn read_json(path: &Path) -> Value {
    serde_json::from_slice(&std::fs::read(path).expect("read")).expect("json")
}

/// The updates among a turn's steps.
fn updates(turn: &Value) -> Vec<&Value> {
    let steps = turn["steps"].as_array().expect("steps").iter();
    steps.filter_map(|step| step.get("update")).collect()
}

fn update<'a>(turn: &'a Value, id: &str, kind: &str) -> &'a Value {
    updates(turn)
        .into_iter()
        .find(|update| update["toolCallId"] == id && update["sessionUpdate"] == kind)
        .expect("update")
}

#[test]
fn claude_transcript_becomes_a_scenario() {
    let dir = tempfile::tempdir().expect("dir");
    let source = claude_transcript(dir.path());
    let before = std::fs::read(&source).expect("read");
    let output = convert(dir.path(), &["frog-session.jsonl"]);
    assert!(output.status.success(), "{}", stderr(&output));
    let said = String::from_utf8_lossy(&output.stdout).into_owned() + &stderr(&output);
    assert!(
        said.contains("2 turns, 5 tool calls, 1 subagents"),
        "{said}"
    );
    assert!(said.contains("private"), "{said}");
    assert!(
        !said.contains("Make the") && !said.contains("jump"),
        "{said}"
    );
    assert_eq!(std::fs::read(&source).expect("read"), before);

    let text = std::fs::read_to_string(dir.path().join(".mock-scenarios/frog-session.json"))
        .expect("scenario");
    assert!(!text.contains("hidden note") && !text.contains("a task ended"));
    let scenario: Value = serde_json::from_str(&text).expect("json");
    let turns = scenario["turns"].as_array().expect("turns");
    assert_eq!(turns.len(), 2);
    let first = &turns[0];
    assert_eq!(first["match"], "Make the frog jump");
    assert_eq!(
        first["steps"][0],
        json!({ "text": { "text": "Looking.", "ms": 1000 } })
    );
    assert_eq!(text.matches("Looking.").count(), 1);

    let call = update(first, "t1", "tool_call");
    assert_eq!(
        (&call["kind"], &call["title"]),
        (&json!("execute"), &json!("ls /made/up/pond-old"))
    );
    assert_eq!(update(first, "t1", "tool_call_update")["status"], "failed");
    let edit = update(first, "t2", "tool_call");
    assert_eq!(edit["title"], "Edit src/frog.js");
    assert_eq!(edit["content"][0]["path"], "{{cwd}}/src/frog.js");
    let child = update(first, "c1", "tool_call");
    assert_eq!(child["_meta"]["claudeCode"]["parentToolUseId"], "t3");
    let order: Vec<&Value> = updates(first).iter().map(|u| &u["toolCallId"]).collect();
    assert_eq!(
        json!(order),
        json!(["t1", "t1", "t2", "t2", "t3", "c1", "c1", null, "t3", null])
    );

    let second = &turns[1];
    assert_eq!(second["stop_reason"], "cancelled");
    assert_eq!(update(second, "t5", "tool_call_update")["status"], "failed");
}

#[tokio::test]
async fn converted_transcript_replays_in_order() {
    let dir = tempfile::tempdir().expect("dir");
    claude_transcript(dir.path());
    let output = convert(dir.path(), &["frog-session.jsonl", "--out=frog.json"]);
    assert!(output.status.success(), "{}", stderr(&output));
    let agent = MockAgent::replay(&dir.path().join("frog.json"));
    let cwd = agent.cwd().to_path_buf();
    agent
        .connect(async |mut conn| {
            let session_id = conn.start(&cwd).await;
            let response = conn.prompt(&session_id, "anything").await?;
            assert_eq!(response.stop_reason, acp::StopReason::EndTurn);
            let updates = conn.drain();
            assert!(message_text(&updates).starts_with("Looking."));
            let edited = updates.iter().any(|update| {
                matches!(update, acp::SessionUpdate::ToolCall(call)
                    if call.locations.iter().any(|l| l.path == cwd.join("src/frog.js")))
            });
            assert!(edited, "{updates:?}");
            let response = conn.prompt(&session_id, "anything else").await?;
            assert_eq!(response.stop_reason, acp::StopReason::Cancelled);
            Ok(())
        })
        .await;
}

fn codex_item(turn: &str, start: i64, end: i64, item: Value) -> Value {
    json!({ "timestamp": at(0), "type": "event_msg", "payload": {
        "type": "item_completed", "turn_id": turn,
        "started_at_ms": start, "completed_at_ms": end, "item": item,
    } })
}

fn codex_text(kind: &str, text: &str) -> Value {
    json!({ "type": kind, "id": text, "content": [{ "type": "text", "text": text }] })
}

#[test]
fn codex_transcript_becomes_a_scenario() {
    let dir = tempfile::tempdir().expect("dir");
    let source = dir.path().join("rollout-newt.jsonl");
    let file = format!("{OLD_CWD}/newt.py");
    let command = |id: &str, script: &str, parsed: Value, code: i32| {
        json!({
            "type": "CommandExecution", "id": id, "command": ["/bin/bash", "-lc", script],
            "cwd": OLD_CWD, "parsed_cmd": [parsed], "aggregated_output": "out\n",
            "exit_code": code, "status": if code == 0 { "completed" } else { "failed" },
        })
    };
    write_lines(
        &source,
        &[
            json!({ "timestamp": at(0), "type": "session_meta", "payload": { "cwd": OLD_CWD } }),
            codex_item("one", 0, 0, codex_text("UserMessage", "Teach the newt")),
            codex_item(
                "one",
                100,
                500,
                json!({
                    "type": "Reasoning", "id": "r", "summary_text": ["Newts swim."],
                }),
            ),
            // Finished before the slower call that began earlier.
            codex_item(
                "one",
                700,
                900,
                command(
                    "quick",
                    "cat newt.py",
                    json!({
                        "type": "read", "name": "newt.py", "path": "newt.py",
                    }),
                    0,
                ),
            ),
            codex_item(
                "one",
                600,
                2_000,
                command(
                    "slow",
                    "make swim",
                    json!({
                        "type": "unknown", "cmd": "make swim",
                    }),
                    2,
                ),
            ),
            codex_item(
                "one",
                2_100,
                2_100,
                codex_text("UserMessage", "and quickly"),
            ),
            codex_item(
                "one",
                2_200,
                2_300,
                json!({
                    "type": "FileChange", "id": "patch", "status": "completed",
                    "changes": { file: {
                        "type": "update", "unified_diff": "@@ -1,2 +1,2 @@\n a\n-walk\n+swim\n",
                    } },
                }),
            ),
            codex_item("one", 2_400, 2_900, codex_text("AgentMessage", "It swims.")),
        ],
    );
    let output = convert(dir.path(), &["rollout-newt.jsonl", "--out", "newt.json"]);
    assert!(output.status.success(), "{}", stderr(&output));
    let scenario = read_json(&dir.path().join("newt.json"));
    let turns = scenario["turns"].as_array().expect("turns");
    assert_eq!(turns.len(), 1, "input to a running turn starts none");
    let turn = &turns[0];
    let order: Vec<&Value> = updates(turn).iter().map(|u| &u["toolCallId"]).collect();
    assert_eq!(
        json!(order),
        json!(["slow", "quick", "quick", "slow", "patch", "patch"])
    );
    assert_eq!(update(turn, "quick", "tool_call")["kind"], "read");
    let slow = update(turn, "slow", "tool_call_update");
    assert_eq!(slow["status"], "failed");
    assert_eq!(slow["rawOutput"], json!({ "exit_code": 2 }));
    assert_eq!(
        update(turn, "patch", "tool_call")["content"][0],
        json!({ "type": "diff", "path": "{{cwd}}/newt.py",
                "oldText": "a\nwalk\n", "newText": "a\nswim\n" })
    );
}

#[test]
fn an_existing_scenario_is_kept_unless_forced() {
    let dir = tempfile::tempdir().expect("dir");
    claude_transcript(dir.path());
    let out = dir.path().join("kept.json");
    std::fs::write(&out, "mine").expect("write");
    let output = convert(dir.path(), &["frog-session.jsonl", "--out", "kept.json"]);
    assert_eq!(output.status.code(), Some(2));
    assert!(stderr(&output).contains("--force"), "{}", stderr(&output));
    assert_eq!(std::fs::read_to_string(&out).expect("read"), "mine");
    let args = ["frog-session.jsonl", "--out", "kept.json", "--force"];
    assert!(convert(dir.path(), &args).status.success());
    assert_eq!(read_json(&out)["in_order"], true);
}

#[test]
fn transcripts_are_never_written_to() {
    let dir = tempfile::tempdir().expect("dir");
    let source = claude_transcript(dir.path());
    for name in ["frog-session.jsonl", "frog-session/subagents/agent-1.jsonl"] {
        let before = std::fs::read(dir.path().join(name)).expect("read");
        let args = [source.to_str().expect("path"), "--out", name, "--force"];
        let output = convert(dir.path(), &args);
        assert_eq!(output.status.code(), Some(2), "{name}");
        assert_eq!(std::fs::read(dir.path().join(name)).expect("read"), before);
    }
}

#[test]
fn the_default_place_is_hidden_from_git_and_other_users() {
    let dir = tempfile::tempdir().expect("dir");
    claude_transcript(dir.path());
    assert!(
        convert(dir.path(), &["frog-session.jsonl"])
            .status
            .success()
    );
    let folder = dir.path().join(".mock-scenarios");
    let ignore = std::fs::read_to_string(folder.join(".gitignore")).expect("ignore file");
    assert_eq!(ignore, "*\n");
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let mode = |path: &Path| {
            let meta = std::fs::metadata(path).expect("metadata");
            meta.permissions().mode() & 0o777
        };
        assert_eq!(mode(&folder), 0o700);
        assert_eq!(mode(&folder.join("frog-session.json")), 0o600);
    }
    let repo = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../../.gitignore");
    let repo = std::fs::read_to_string(repo).expect("the repository's ignore file");
    assert!(repo.lines().any(|line| line == ".mock-scenarios/"));

    let help = convert(dir.path(), &["--help"]);
    let help = String::from_utf8_lossy(&help.stdout);
    assert!(
        help.contains("PRIVATE") && help.contains(".mock-scenarios"),
        "{help}"
    );
}

/// Errors must not quote the transcript, which is private.
#[test]
fn errors_do_not_quote_the_file() {
    let dir = tempfile::tempdir().expect("dir");
    std::fs::write(
        dir.path().join("other.jsonl"),
        "{\"secret\": \"newt\"}\nnewt\n",
    )
    .expect("write");
    let output = convert(dir.path(), &["other.jsonl"]);
    assert_eq!(output.status.code(), Some(2));
    let said = stderr(&output);
    assert!(said.contains("neither a Claude Code nor a Codex"), "{said}");
    assert!(!said.contains("newt"), "{said}");
}
