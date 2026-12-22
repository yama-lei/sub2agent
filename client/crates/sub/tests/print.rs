//! `sub-next run -p`: the real binary on the mock agent, through pipes.
#![cfg(unix)]
#![allow(clippy::expect_used, reason = "failures should panic")]

use std::io::Write;
use std::path::{Path, PathBuf};
use std::process::{Command, Output, Stdio};
use std::sync::OnceLock;
use std::time::Duration;

use serde_json::{Value, json};

fn mock_agent() -> PathBuf {
    static AGENT: OnceLock<PathBuf> = OnceLock::new();
    AGENT
        .get_or_init(|| {
            let sub = Path::new(env!("CARGO_BIN_EXE_sub-next"));
            let mut cargo = Command::new(env!("CARGO"));
            cargo.args(["build", "--quiet", "-p", "sub-mock-agent"]);
            if sub.parent().is_some_and(|dir| dir.ends_with("release")) {
                cargo.arg("--release");
            }
            assert!(cargo.status().expect("cargo").success());
            sub.with_file_name("sub-mock-agent")
        })
        .clone()
}

struct Run {
    dir: tempfile::TempDir,
}

impl Run {
    fn new(scenario: &Value) -> Self {
        let dir = tempfile::tempdir().expect("dir");
        let real = dir.path().canonicalize().expect("dir");
        let text = scenario
            .to_string()
            .replace("{dir}", &real.display().to_string());
        std::fs::write(dir.path().join("scenario.json"), text).expect("scenario");
        Self { dir }
    }

    fn command(&self, args: &[&str]) -> Command {
        let mut command = Command::new(env!("CARGO_BIN_EXE_sub-next"));
        command
            .arg("run")
            .args(args)
            .arg("--")
            .arg(mock_agent())
            .arg("--scenario")
            .arg(self.dir.path().join("scenario.json"))
            .current_dir(self.dir.path())
            // Never the settings of whoever runs the tests.
            .env(
                "SUB2AGENT_CONFIG",
                self.dir.path().join("config/config.toml"),
            )
            .env("XDG_STATE_HOME", self.dir.path().join("state"))
            .env("HOME", self.dir.path())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped());
        command
    }

    fn output(&self, args: &[&str], stdin: &str) -> Output {
        let mut child = self
            .command(args)
            .stdin(Stdio::piped())
            .spawn()
            .expect("sub-next");
        let mut input = child.stdin.take().expect("stdin");
        input.write_all(stdin.as_bytes()).expect("write");
        drop(input);
        child.wait_with_output().expect("output")
    }
}

fn reply(steps: Value) -> Value {
    json!({"turns": [{"match": "", "steps": steps}]})
}

fn text(output: &Output) -> (String, String) {
    (
        String::from_utf8_lossy(&output.stdout).into_owned(),
        String::from_utf8_lossy(&output.stderr).into_owned(),
    )
}

fn result(output: &Output) -> Value {
    let (out, _) = text(output);
    let last = out.lines().last().expect("a line");
    serde_json::from_str(last).expect("json")
}

#[test]
fn print_writes_the_reply_and_exits_zero() {
    let run = Run::new(&reply(json!([
        {"thought": "hidden"},
        {"text": "Hello \u{1b}]0;evil\u{7}there"}
    ])));
    let output = run.output(&["-p", "hi"], "");
    let (out, err) = text(&output);
    assert_eq!(output.status.code(), Some(0), "{err}");
    assert_eq!(out, "Hello there\n");
}

#[test]
fn piped_input_goes_after_the_prompt() {
    let run = Run::new(&reply(json!([{"text": "Got: {{prompt}}"}])));
    let output = run.output(&["-p", "review this"], "the diff\n");
    let (out, err) = text(&output);
    assert_eq!(output.status.code(), Some(0), "{err}");
    assert_eq!(out, "Got: review this\n\nthe diff\n");
    let output = run.output(&["-p"], "only piped");
    assert_eq!(text(&output).0, "Got: only piped\n");
}

#[test]
fn nothing_to_send_is_a_usage_error() {
    let run = Run::new(&reply(json!([{"text": "never"}])));
    let output = run.output(&["-p"], "  \n");
    let (out, err) = text(&output);
    assert_eq!(output.status.code(), Some(2), "{err}");
    assert!(out.is_empty());
    assert!(err.contains("Nothing to send"), "{err}");
    let output = run.output(&["--output-format", "json"], "");
    assert_eq!(output.status.code(), Some(2), "-p is needed");
}

#[test]
fn json_and_stream_json_describe_the_turn() {
    let run = Run::new(&reply(json!([{"text": "Done."}])));
    let output = run.output(&["-p", "go", "--output-format", "json"], "");
    assert_eq!(output.status.code(), Some(0));
    let (out, _) = text(&output);
    assert_eq!(out.lines().count(), 1, "{out}");
    let value = result(&output);
    assert_eq!(value["result"], "Done.");
    assert_eq!(value["is_error"], false);
    assert_eq!(value["stop_reason"], "end_turn");
    assert!(value["session_id"].is_string());

    let output = run.output(&["-p", "go", "--output-format", "stream-json"], "");
    assert_eq!(output.status.code(), Some(0));
    let (out, _) = text(&output);
    let lines: Vec<Value> = out
        .lines()
        .map(|line| serde_json::from_str(line).expect("json"))
        .collect();
    assert_eq!(lines[0]["type"], "init");
    assert!(lines.iter().any(|l| l["type"] == "update"
        && l["update"]["sessionUpdate"] == "agent_message_chunk"));
    assert_eq!(lines.last().expect("result")["result"], "Done.");
}

#[test]
fn a_permission_request_is_refused_without_a_terminal() {
    let run = Run::new(&reply(json!([
        {"permission": {
            "tool_call": {"toolCallId": "t", "title": "Wipe the disk", "kind": "execute"},
            "options": [{"optionId": "yes", "name": "Yes", "kind": "allow_once"},
                        {"optionId": "no", "name": "No", "kind": "reject_once"}],
            "on": {"yes": [{"text": "WIPED"}], "no": [{"text": "kept"}]}
        }}
    ])));
    let output = run.output(&["-p", "go", "--output-format", "json"], "");
    let (_, err) = text(&output);
    assert_eq!(output.status.code(), Some(4), "{err}");
    assert!(err.contains("Refused: Wipe the disk"), "{err}");
    let value = result(&output);
    assert_eq!(value["result"], "kept");
    assert_eq!(value["permission_denials"][0]["title"], "Wipe the disk");
}

#[test]
fn a_failed_turn_and_a_missing_login_have_their_own_codes() {
    let run = Run::new(&reply(json!([{"fail": {"message": "out of tokens"}}])));
    let output = run.output(&["-p", "go"], "");
    let (_, err) = text(&output);
    assert_eq!(output.status.code(), Some(1), "{err}");
    assert!(err.contains("out of tokens"), "{err}");

    let run = Run::new(&json!({
        "require_auth": true,
        "auth_methods": [{"id": "login", "name": "Log in with the browser"}]
    }));
    let output = run.output(&["-p", "go", "--output-format", "json"], "");
    let (_, err) = text(&output);
    assert_eq!(output.status.code(), Some(3), "{err}");
    assert!(err.contains("/login"), "{err}");
    assert_eq!(result(&output)["exit_code"], 3);
}

#[test]
fn an_interrupt_cancels_and_exits_130() {
    let run = Run::new(&reply(
        json!([{"text": "working"}, {"wait_for_cancel": true}]),
    ));
    let child = run
        .command(&["-p", "go"])
        .stdin(Stdio::null())
        .spawn()
        .expect("sub-next");
    std::thread::sleep(Duration::from_millis(1500));
    let status = Command::new("kill")
        .args(["-INT", &child.id().to_string()])
        .status()
        .expect("kill");
    assert!(status.success());
    let output = child.wait_with_output().expect("output");
    assert_eq!(output.status.code(), Some(130), "{}", text(&output).1);
}

#[test]
fn print_goes_on_with_an_earlier_conversation() {
    let said = |text: &str| json!({"sessionUpdate": "user_message_chunk", "content": {"type": "text", "text": text}});
    let answered = |text: &str| json!({"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": text}});
    let session = |id: &str, time: &str| {
        json!({"session_id": id, "cwd": "{dir}", "title": id, "updated_at": time,
               "history": [said("before"), answered(&format!("old answer of {id}"))]})
    };
    let mut scenario = reply(json!([{"text": "new answer in {{session_id}}"}]));
    scenario["sessions"] = json!([
        session("first", "2026-01-01T00:00:00Z"),
        session("second", "2026-02-01T00:00:00Z"),
    ]);
    // Without resume, the conversation is loaded and its replay left out.
    for resume in [true, false] {
        scenario["capabilities"] = json!({"resume": resume});
        let run = Run::new(&scenario);
        let output = run.output(&["-p", "again", "-c"], "");
        let (out, err) = text(&output);
        assert_eq!(output.status.code(), Some(0), "{err}");
        assert_eq!(out, "new answer in second\n");
        let output = run.output(&["-p", "again", "--resume", "first"], "");
        assert_eq!(text(&output).0, "new answer in first\n");
    }
}

/// A relay can outlive an upgrade. Do not send it a load or prompt if it
/// has not opted into isolated scripted turns.
#[test]
fn an_old_host_cannot_receive_a_scripted_prompt_without_print_isolation() {
    let dir = tempfile::tempdir().expect("dir");
    let command = r#"
        IFS= read -r message || exit 1
        id=$(printf '%s' "$message" | sed -nE 's/.*"id":("[^"]*"|[0-9]+).*/\1/p')
        printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"_meta":{"com.subagent/session":{"version":1}}}}}\n' "$id"
        if IFS= read -r more; then
            echo unexpected > sent
        fi
    "#;
    let output = Command::new(env!("CARGO_BIN_EXE_sub-next"))
        .args(["run", "-p", "test", "--", "sh", "-c", command])
        .current_dir(dir.path())
        .env("HOME", dir.path())
        .env("SUB2AGENT_CONFIG", dir.path().join("config.toml"))
        .stdin(Stdio::null())
        .output()
        .expect("run");
    assert_eq!(output.status.code(), Some(1), "{output:?}");
    assert!(output.stdout.is_empty());
    assert!(
        String::from_utf8_lossy(&output.stderr).contains("isolate scripted turns"),
        "{output:?}"
    );
    assert!(!dir.path().join("sent").exists());
}
