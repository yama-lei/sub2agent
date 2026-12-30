//! What the Local Host adds when the interface talks to it through
//! `sub-next acp`: the exit dialog of a running turn, and `/attach`.

use std::path::Path;
use std::process::Command;
use std::time::{Duration, Instant};

use serde_json::{Value, json};

use crate::harness::{App, Setup, mock_agent};

/// `slow` runs for a while; anything else is answered at once.
fn scenario() -> Value {
    json!({"turns": [
        {"match": "slow", "steps": [{"sleep_ms": 3000}, {"text": "Slow work done"}]},
        {"match": "", "steps": [{"text": "Quick answer"}]},
    ]})
}

fn config(dir: &Path) -> std::path::PathBuf {
    dir.join("config/config.toml")
}

/// A config whose only agent is the mock, and how to start the interface
/// on it through the Local Host.
fn setup(dir: &Path) -> (Setup, Vec<String>) {
    std::fs::create_dir_all(dir.join("config")).expect("config dir");
    let scenario_path = dir.join("host-scenario.json");
    std::fs::write(&scenario_path, scenario().to_string()).expect("scenario");
    let command = [
        mock_agent().display().to_string(),
        "--scenario".into(),
        scenario_path.display().to_string(),
    ];
    let text = format!(
        "[[local.agents]]\nid = \"mock\"\nname = \"Mock\"\ncommand = {}\n",
        serde_json::to_string(&command).expect("json")
    );
    std::fs::write(config(dir), text).expect("config");
    let mut setup = Setup::new(Value::Null);
    setup.env = vec![
        ("HOME".into(), dir.display().to_string()),
        (
            "XDG_RUNTIME_DIR".into(),
            dir.join("run").display().to_string(),
        ),
    ];
    let agent = vec![
        env!("CARGO_BIN_EXE_sub-next").to_string(),
        "acp".into(),
        "local:mock".into(),
        "--config".into(),
        config(dir).display().to_string(),
    ];
    (setup, agent)
}

fn start(dir: tempfile::TempDir) -> App {
    let (setup, agent) = setup(dir.path());
    let app = setup.run(dir, &agent);
    // Connected, and the session is open.
    app.see("◈ sub  /  Mock ");
    app.see("Mock Fast");
    app
}

fn host(dir: &Path, op: &str) -> std::process::Output {
    Command::new(env!("CARGO_BIN_EXE_sub-next"))
        .args(["host", op, "--config"])
        .arg(config(dir))
        .env("HOME", dir)
        .env("XDG_RUNTIME_DIR", dir.join("run"))
        .env_remove("SUB2AGENT_CONFIG")
        .output()
        .expect("sub-next host")
}

/// Stops the Host the interface started; it refuses while work goes on.
pub(super) fn stop_host(dir: &Path) {
    let start = Instant::now();
    loop {
        let output = host(dir, "stop");
        if output.status.success() {
            return;
        }
        let text = String::from_utf8_lossy(&output.stderr);
        assert!(
            start.elapsed() < Duration::from_secs(90),
            "host stop: {text}"
        );
        std::thread::sleep(Duration::from_millis(200));
    }
}

/// Starts a slow turn and asks to quit while it runs.
fn quit_while_running(app: &mut App) {
    app.send("slow job");
    app.see("slow job");
    std::thread::sleep(Duration::from_millis(300));
    app.send("/exit");
    app.see("A turn is still running");
    app.see("Continue in background");
}

/// Sends the running turn to the background. "Working" shows before the
/// Host has confirmed the turn, and until then the interface refuses.
fn background(app: &mut App) {
    app.see("for shortcuts");
    for _ in 0..5 {
        // Not `send`: the refusal hides the hint that it waits for.
        app.keys("/bg\r");
        std::thread::sleep(Duration::from_millis(300));
        if !app.text().contains("has not confirmed this turn") {
            return;
        }
    }
    panic!("the Host never confirmed the turn:\n{}", app.text());
}

/// Picks the answer at `at` in the exit dialog.
fn pick(app: &mut App, at: usize) {
    app.keys(&crate::DOWN.repeat(at));
    app.keys("\r");
}

/// A second terminal joins the conversation through `/attach`.
fn attach(dir: tempfile::TempDir) -> App {
    let mut app = start(dir);
    app.send("/attach");
    app.see("Live work");
    app.see("local:mock");
    app.keys("\r");
    app
}

#[test]
fn background_keeps_the_turn_going_after_the_terminal_leaves() {
    let dir = tempfile::tempdir().expect("dir");
    let mut app = start(dir);
    quit_while_running(&mut app);
    pick(&mut app, 1);
    assert!(app.ended(), "sub-next failed:\n{}", app.text());
    let dir = app.take_dir();
    // The turn was not cancelled: it ends on its own and shows in a new
    // terminal that joins.
    let mut other = attach(dir);
    other.see("Slow work done");
    other.send("/exit");
    assert!(other.ended(), "sub-next failed");
    let dir = other.take_dir();
    stop_host(dir.path());
}

#[test]
fn stop_and_exit_cancels_the_turn() {
    let dir = tempfile::tempdir().expect("dir");
    let mut app = start(dir);
    quit_while_running(&mut app);
    pick(&mut app, 0);
    assert!(app.ended(), "sub-next failed:\n{}", app.text());
    let dir = app.take_dir();
    let mut other = attach(dir);
    other.see("slow job");
    // Longer than the turn would have taken.
    std::thread::sleep(Duration::from_secs(4));
    assert!(!other.text().contains("Slow work done"), "{}", other.text());
    other.send("/exit");
    assert!(other.ended(), "sub-next failed");
    let dir = other.take_dir();
    stop_host(dir.path());
}

#[test]
fn cancel_in_the_exit_dialog_stays() {
    let dir = tempfile::tempdir().expect("dir");
    let mut app = start(dir);
    quit_while_running(&mut app);
    pick(&mut app, 2);
    app.gone("A turn is still running");
    app.see("Slow work done");
    app.gone("esc to interrupt");
    // The Host echoes the message to every terminal, this one too.
    assert_eq!(app.text().matches("slow job").count(), 1, "{}", app.text());
    // Idle now: quitting asks nothing.
    app.send("/exit");
    assert!(app.ended(), "sub-next failed");
    let dir = app.take_dir();
    stop_host(dir.path());
}

/// An agent that is not the Local Host cannot keep a turn going: quitting
/// asks nothing, and `/attach` is not offered.
#[test]
fn without_the_host_quitting_asks_nothing() {
    let mut app = App::mock(scenario());
    app.send("slow job");
    app.see("slow job");
    app.keys("/atta");
    app.see("❯ /atta");
    std::thread::sleep(Duration::from_millis(300));
    assert!(!app.text().contains("/attach"), "{}", app.text());
    app.keys(&"\x7f".repeat(5));
    app.send("/exit");
    assert!(app.ended(), "sub-next failed");
}

/// The final prompt event used to dismiss the exit picker and then wait
/// forever for another key before the TUI would actually quit.
#[test]
fn exit_dialog_end_of_turn_does_not_need_an_extra_key() {
    let dir = tempfile::tempdir().expect("dir");
    let mut app = start(dir);
    quit_while_running(&mut app);
    assert!(app.ended(), "sub-next failed:\n{}", app.text());
    app.assert_restored();
    stop_host(app.dir.path());
}

/// Two independently managed agents, both using the same local directory.
fn managed(dir: tempfile::TempDir, args: &[&str]) -> App {
    let (setup, _) = setup(dir.path());
    // Speaks first, which shows that the Host has confirmed the turn, and then
    // runs long enough to get through the pickers on a slow machine.
    let mut script = scenario();
    script["turns"][0]["steps"] = json!([
        {"text": "Slow work began. "}, {"sleep_ms": 8000}, {"text": "Slow work done"}
    ]);
    std::fs::write(dir.path().join("host-scenario.json"), script.to_string()).expect("scenario");
    let other = dir.path().join("other.json");
    let script = json!({"turns":[{"match":"","steps":[{"text":"Second answered"}]}]});
    std::fs::write(&other, script.to_string()).expect("second script");
    let local = serde_json::to_string(&[
        mock_agent().display().to_string(),
        "--scenario".into(),
        other.display().to_string(),
    ])
    .expect("command");
    use std::io::Write;
    let mut cfg = std::fs::OpenOptions::new()
        .append(true)
        .open(config(dir.path()))
        .expect("config");
    writeln!(
        cfg,
        "\n[[local.agents]]\nid = \"second\"\nname = \"Second\"\ncommand = {local}"
    )
    .expect("config");
    writeln!(
        cfg,
        "\n[[local.agents]]\nid = \"broken\"\nname = \"Broken\"\ncommand = [\"sh\", \"-c\", \"exit 1\"]"
    )
    .expect("config");
    setup.args(args).start_bare(dir)
}

#[test]
fn switching_agents_keeps_the_old_task_and_reattaches_without_a_duplicate_prompt() {
    let mut app = managed(
        tempfile::tempdir().expect("dir"),
        &["--agent", "local:mock"],
    );
    app.see("Mock Fast");
    app.send("slow job");
    app.see("Slow work began");
    app.send("/agent");
    app.see("Second");
    app.keys("Second\r");
    app.see("A turn is still running");
    app.keys("background\r");
    app.see("Second · local");
    app.send("new job");
    app.see("Second answered");
    app.gone("slow job");
    app.send("/attach");
    app.see("local:mock");
    app.see("slow job");
    app.keys("\r");
    app.see("Slow work done");
    app.gone("Second answered");
    assert_eq!(
        app.text().matches("❯ slow job").count(),
        1,
        "{}",
        app.text()
    );
    app.send("again");
    app.see("Quick answer");
    app.send("/exit");
    assert!(app.ended());
    app.see("--resume=s_");
    let mut more = managed(app.take_dir(), &["-c"]);
    more.see("Quick answer");
    more.send("/exit");
    assert!(more.ended());
    stop_host(more.dir.path());
}

#[test]
fn failed_agent_switch_leaves_source_ready_and_never_sends_the_target_draft() {
    let mut app = managed(
        tempfile::tempdir().expect("dir"),
        &["--agent", "local:mock"],
    );
    app.see("Mock Fast");
    app.send("source job");
    app.see("Quick answer");
    app.gone("esc to interrupt");
    app.send("/agent");
    app.see("Broken");
    app.keys("Broken\r");
    app.see("Start fresh");
    app.keys("\r");
    app.see("Could not switch");
    app.see("source job");
    app.send("another");
    app.until("second reply", |s| {
        s.contents().matches("Quick answer").count() == 2
    });
    app.send("/exit");
    assert!(app.ended());
    stop_host(app.dir.path());
}

#[test]
fn bg_returns_to_agent_picker_and_alt_s_joins_live_work() {
    let mut app = managed(
        tempfile::tempdir().expect("dir"),
        &["--agent", "local:mock"],
    );
    app.see("Mock Fast");
    app.send("slow job");
    app.see("Working");
    background(&mut app);
    app.see("Second");
    app.keys("\x1bs");
    app.see("Resume a conversation");
    app.see("local:mock");
    app.keys("\r");
    app.see("Slow work done");
    app.send("/exit");
    assert!(app.ended());
    stop_host(app.dir.path());
}

/// A real terminal closes, an approval arrives with no client, another
/// terminal attaches to the original job. No background grant or replay
/// may answer the question for the user.
#[test]
fn a_detached_turn_returns_with_its_unanswered_permission() {
    let dir = tempfile::tempdir().expect("dir");
    let (setup, _) = setup(dir.path());
    let delayed = json!({"turns":[
        {"match":"asked", "steps":[
            {"text":"DETACH NOW"},
            {"sleep_ms":2200},
            {"permission":{
                "tool_call":{"toolCallId":"t1","title":"Review a file","kind":"execute"},
                "options":[
                    {"optionId":"a","name":"Allow once","kind":"allow_once"},
                    {"optionId":"d","name":"Deny","kind":"reject_once"}
                ],
                "on":{
                    "a":[{"text":"ALLOWED"}],
                    "d":[{"text":"DENIED"}],
                    "cancelled":[{"text":"CANCELLED"}]
                }
            }}
        ]},
        {"match":"","steps":[{"text":"normal turn"}]}
    ]});
    std::fs::write(dir.path().join("host-scenario.json"), delayed.to_string()).expect("scenario");
    let mut resume = Setup::new(Value::Null).args(&["-c"]);
    resume.env.clone_from(&setup.env);
    let mut app = setup.args(&["--agent", "local:mock"]).start_bare(dir);
    app.see("Mock Fast");
    app.send("asked");
    app.see("DETACH NOW");
    app.send("/exit");
    app.see("Continue in background");
    pick(&mut app, 1);
    assert!(app.ended(), "sub exited unexpectedly:\n{}", app.text());
    app.assert_restored();
    let dir = app.take_dir();
    drop(app);
    // Wait past the 15 second unattended grace. The turn must still be waiting.
    std::thread::sleep(Duration::from_secs(17));
    let mut other = resume.start_bare(dir);
    other.question("Do you want to run this command?");
    other.see("Review a file");
    other.keys("2");
    other.see("DENIED");
    assert!(
        !other.text().contains("ALLOWED") && !other.text().contains("CANCELLED"),
        "{}",
        other.text()
    );
    assert_eq!(
        other.text().matches("DETACH NOW").count(),
        1,
        "{}",
        other.text()
    );
    other.send("another turn");
    other.see("normal turn");
    other.send("/exit");
    assert!(other.ended());
    let dir = other.take_dir();
    stop_host(dir.path());
}

/// A selected ACP process may never answer initialize. The user must be
/// able to leave the TUI without waiting for this process to respond.
#[test]
fn an_unresponsive_agent_does_not_trap_the_terminal_during_a_switch() {
    use std::io::Write;
    let dir = tempfile::tempdir().expect("dir");
    let (setup, _) = setup(dir.path());
    let mut cfg = std::fs::OpenOptions::new()
        .append(true)
        .open(config(dir.path()))
        .expect("config");
    writeln!(cfg, "\n[[local.agents]]\nid = \"stalled\"\nname = \"Stalled\"\ncommand = [\"/bin/sh\", \"-c\", \"exec sleep 25\"]").expect("config");
    let mut app = setup.args(&["--agent", "local:mock"]).start_bare(dir);
    app.see("Mock Fast");
    app.send("/agent");
    app.see("Stalled");
    app.keys("Stalled\r");
    app.see("Starting");
    app.keys(crate::CTRL_C);
    app.see("again to exit");
    app.keys(crate::CTRL_C);
    assert!(app.ended(), "{}", app.text());
    app.assert_restored();
    stop_host(app.dir.path());
}

#[test]
fn escape_during_switch_restores_source_and_unsent_target_input() {
    use std::io::Write;
    let dir = tempfile::tempdir().expect("dir");
    let (setup, _) = setup(dir.path());
    let mut cfg = std::fs::OpenOptions::new()
        .append(true)
        .open(config(dir.path()))
        .expect("config");
    writeln!(cfg, "\n[[local.agents]]\nid = \"stalled\"\nname = \"Stalled\"\ncommand = [\"/bin/sh\", \"-c\", \"exec sleep 25\"]").expect("config");
    let mut app = setup.args(&["--agent", "local:mock"]).start_bare(dir);
    app.see("Mock Fast");
    app.send("/agent");
    app.see("Stalled");
    app.keys("Stalled\r");
    app.see("Starting");
    app.send("private draft");
    app.keys(crate::ESC);
    app.see("Switch cancelled");
    app.see("Mock Fast");
    app.see("❯ private draft");
    assert!(!app.text().contains("Quick answer"), "{}", app.text());
    app.keys("\x15");
    app.send("source");
    app.see("Quick answer");
    app.send("/exit");
    assert!(app.ended());
    stop_host(app.dir.path());
}

#[test]
fn renamed_live_session_is_searchable_across_agents() {
    let mut app = managed(
        tempfile::tempdir().expect("dir"),
        &["--agent", "local:mock"],
    );
    app.see("Mock Fast");
    app.send("first question");
    app.see("Quick answer");
    app.send("/rename 原生终端");
    app.see("Conversation renamed");
    app.see("原生终端");
    app.send("/new");
    app.gone("Quick answer");
    app.see("Mock Fast");
    app.send("/resume 原生");
    app.see("local:mock");
    app.see("原生终端");
    app.keys("\r");
    app.see("Quick answer");
    app.send("/exit");
    assert!(app.ended());
    stop_host(app.dir.path());
}
/// A scripted follow-up must not reply to the interactive turn's previous
/// permission or print text from the other turn as part of its own output.
#[test]
fn print_continue_does_not_answer_an_existing_interactive_permission() {
    let dir = tempfile::tempdir().expect("dir");
    let (setup, _) = setup(dir.path());
    let scenario = json!({"turns":[
        {"match":"human", "steps":[{"permission":{
            "tool_call":{"toolCallId":"edit","title":"Edit a file","kind":"edit"},
            "on":{
                "reject_once":[{"text":"human rejected"}],
                "allow_once":[{"text":"human allowed"}],
                "cancelled":[{"text":"human cancelled"}]
            }
        }}]},
        {"match":"","steps":[{"text":"script started"}]}
    ]});
    std::fs::write(dir.path().join("host-scenario.json"), scenario.to_string()).expect("scenario");
    let mut app = setup.args(&["--agent", "local:mock"]).start_bare(dir);
    app.see("Mock Fast");
    app.send("human");
    app.question("Do you want to make this change?");
    let mut script = Command::new(env!("CARGO_BIN_EXE_sub-next"))
        .args(["-c", "-p", "script"])
        .current_dir(app.dir.path())
        .env("HOME", app.dir.path())
        .env("XDG_RUNTIME_DIR", app.dir.path().join("run"))
        .env("SUB2AGENT_CONFIG", config(app.dir.path()))
        .env_remove("SUB2AGENT_SERVER")
        .env_remove("SUB2AGENT_TOKEN")
        .stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::piped())
        .stderr(std::process::Stdio::piped())
        .spawn()
        .expect("script");
    let deadline = Instant::now() + Duration::from_secs(10);
    while script.try_wait().expect("poll").is_none() {
        if Instant::now() >= deadline {
            let _ = script.kill();
            let _ = script.wait();
            panic!("a script must fail promptly if a human approval is pending");
        }
        std::thread::sleep(Duration::from_millis(20));
    }
    let result = script.wait_with_output().expect("script");

    let out = String::from_utf8_lossy(&result.stdout);
    assert!(out.is_empty() && !result.status.success(), "{result:?}");
    app.see("Do you want to make this change?");
    app.keys("1");
    app.see("human allowed");
    app.gone("esc to interrupt");
    app.send("/exit");
    assert!(app.ended());
    stop_host(app.dir.path());
}

/// A real TUI and Host relay must preserve session-scoped forms through
/// initialization, route answers to the correct turn, and allow cancellation.
#[test]
fn host_routes_form_answers_and_cancellation_to_the_agent() {
    let dir = tempfile::tempdir().expect("dir");
    let (setup, agent) = setup(dir.path());
    let forms = json!({"turns":[{"match":"", "steps":[{
        "elicitation":{"mode":"form","message":"Pick a name",
          "requestedSchema":{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}},
        "on":{"accept":[{"text":"welcome {{elicitation.name}}"}],
              "cancel":[{"text":"form cancelled"}]}
    }]}]});
    std::fs::write(dir.path().join("host-scenario.json"), forms.to_string()).expect("scenario");
    let mut app = setup.run(dir, &agent);
    app.see("Mock Fast");
    app.send("first");
    app.question("Pick a name");
    app.keys("李雷\t\r");
    app.see("welcome 李雷");
    app.send("second");
    app.question("Pick a name");
    app.keys(crate::ESC);
    app.see("form cancelled");
    app.gone("Working…");
    app.send("/exit");
    assert!(app.ended());
    stop_host(app.dir.path());
}

#[test]
fn a_pending_permission_can_be_left_and_safely_rejoined_in_one_terminal() {
    let dir = tempfile::tempdir().expect("dir");
    let (setup, _) = setup(dir.path());
    let scenario = json!({"turns":[
        {"match":"ask before editing","steps":[{"permission":{
            "tool_call":{"toolCallId":"edit","title":"Review before editing","kind":"edit"},
            "on":{"reject_once":[{"text":"rejected by user"}],"allow_once":[{"text":"unexpected approval"}],"cancelled":[{"text":"unexpected cancellation"}]}
        }}]},
        {"match":"","steps":[{"text":"other reply"}]}
    ]});
    std::fs::write(dir.path().join("host-scenario.json"), scenario.to_string()).expect("scenario");
    let mut app = setup.args(&["--agent", "local:mock"]).start_bare(dir);
    app.see("Mock Fast");
    app.send("first conversation");
    app.see("other reply");
    app.gone("esc to interrupt");
    app.send("/new");
    app.gone("other reply");
    app.see("Mock Fast");
    app.send("ask before editing");
    app.question("Do you want to make this change?");
    app.keys("\x1bs");
    app.see("Resume a conversation");
    app.see("first conversation");
    app.keys(crate::ESC);
    app.question("Do you want to make this change?");
    app.keys("\x1bs");
    app.see("first conversation");
    app.keys("first conversation\r");
    app.see("Continue in background");
    app.keys("background\r");
    app.see("other reply");
    app.send("/attach");
    app.see("waiting");
    app.keys("\r");
    app.question("Do you want to make this change?");
    app.keys("3");
    app.see("rejected by user");
    assert!(!app.text().contains("unexpected"), "{}", app.text());
    app.send("/exit");
    assert!(app.ended());
    stop_host(app.dir.path());
}

#[test]
fn agent_picker_reports_running_turns_and_reopens_the_same_session() {
    let mut app = managed(
        tempfile::tempdir().expect("directory"),
        &["--agent", "local:mock"],
    );
    app.see("Mock Fast");
    app.send("slow job");
    app.see("Working");
    background(&mut app);
    app.see("1 running");
    app.keys("\x1bs");
    app.see("local:mock");
    app.keys("\r");
    app.see("Slow work done");
    app.send("/exit");
    assert!(app.ended());
    stop_host(app.dir.path());
}

/// A draft and the message saved with Ctrl+S must follow their original
/// conversation even when two sessions use the same agent in the same cwd.
#[test]
fn switching_sessions_never_moves_an_unsent_draft_or_stash_to_another_turn() {
    let mut app = managed(
        tempfile::tempdir().expect("dir"),
        &["--agent", "local:mock"],
    );
    app.see("Mock Fast");
    app.send("first topic");
    app.see("Quick answer");
    app.gone("esc to interrupt");
    app.send("/new");
    app.gone("Quick answer");
    app.see("Mock Fast");
    app.send("second topic");
    app.see("Quick answer");
    app.gone("esc to interrupt");
    app.keys("a private note\x13");
    app.gone("a private note");
    app.keys("unfinished work");
    app.see("❯ unfinished work");
    app.keys("\x1bs");
    app.see("first topic");
    app.keys("first topic\r");
    app.see("❯ first topic");
    assert!(!app.text().contains("unfinished work"), "{}", app.text());
    app.send("another question");
    app.until("second answer", |s| {
        s.contents().matches("Quick answer").count() == 2
    });
    assert!(!app.text().contains("a private note"), "{}", app.text());
    app.gone("esc to interrupt");
    app.keys("\x1bs");
    app.see("second topic");
    app.keys("second topic\r");
    app.see("❯ second topic");
    app.see("❯ unfinished work");
    app.keys("\r");
    app.see("❯ a private note");
    app.gone("esc to interrupt");
    app.keys("\x15");
    app.send("/exit");
    assert!(app.ended());
    stop_host(app.dir.path());
}

#[test]
fn opening_a_new_conversation_does_not_append_a_second_copy_of_the_input_history() {
    let mut app = managed(
        tempfile::tempdir().expect("dir"),
        &["--agent", "local:mock"],
    );
    app.see("Mock Fast");
    app.send("original message");
    app.see("Quick answer");
    app.gone("esc to interrupt");
    app.send("/clear");
    app.gone("Quick answer");
    app.see("Mock Fast");
    app.send("new topic");
    app.see("Quick answer");
    app.gone("esc to interrupt");
    app.keys(crate::UP);
    app.see("❯ new topic");
    app.keys(crate::UP);
    app.see("❯ /clear");
    app.keys(crate::UP);
    app.see("❯ original message");
    app.keys(crate::UP);
    app.keys("!");
    app.see("❯ original message!");
    app.keys("\x15");
    app.send("/exit");
    assert!(app.ended());
    stop_host(app.dir.path());
}

fn project_command(dir: &Path, args: &[&str]) -> std::process::Output {
    Command::new(env!("CARGO_BIN_EXE_sub-next"))
        .args(args)
        .current_dir(dir)
        .env("HOME", dir)
        .env("XDG_RUNTIME_DIR", dir.join("run"))
        .env("SUB2AGENT_CONFIG", config(dir))
        .env_remove("SUB2AGENT_SERVER")
        .env_remove("SUB2AGENT_TOKEN")
        .stdin(std::process::Stdio::null())
        .output()
        .expect("project command")
}

#[test]
fn stop_targets_one_background_turn_in_the_requested_workspace_without_answering_approvals() {
    let dir = tempfile::tempdir().expect("project");
    let (setup, _) = setup(dir.path());
    let example = json!({"turns":[
        {"match":"ask first","steps":[{"permission":{
            "tool_call":{"toolCallId":"edit","title":"Wait for a human","kind":"edit"},
            "on":{"allow_once":[{"text":"wrong approval"}],"reject_once":[{"text":"wrong refusal"}]}
        }}]},
        {"match":"other work","steps":[{"text":"Still working"},{"wait_for_cancel":true}]},
        {"match":"","steps":[{"text":"Another round"}]}
    ]});
    std::fs::write(dir.path().join("host-scenario.json"), example.to_string()).expect("scenario");
    std::fs::create_dir(dir.path().join("other")).expect("other workspace");
    let absent = project_command(dir.path(), &["stop", "s_absent"]);
    assert!(!absent.status.success());
    assert!(
        String::from_utf8_lossy(&absent.stderr).contains("no Local Host"),
        "{absent:?}"
    );
    assert!(!dir.path().join("config/host/host.log").exists());
    let mut other = Setup::new(Value::Null);
    other.env.clone_from(&setup.env);
    let mut app = setup.args(&["--agent", "local:mock"]).start_bare(dir);
    app.see("Mock Fast");
    app.send("ask first");
    app.question("Wait for a human");
    app.keys(&crate::CTRL_D.repeat(2));
    app.see("Continue in background");
    app.keys("background\r");
    assert!(app.ended());
    let mut app = {
        let dir = app.take_dir();
        other.args(&["--agent", "local:mock"]).start_bare(dir)
    };
    app.see("Mock Fast");
    app.send("other work");
    app.see("Still working");
    let dir = app.dir.path();
    let sessions = || {
        let out = project_command(dir, &["sessions", "--json"]);
        assert!(out.status.success(), "{out:?}");
        serde_json::from_slice::<Vec<Value>>(&out.stdout).expect("session rows")
    };
    let first = sessions()
        .into_iter()
        .find(|row| row["title"] == "ask first")
        .expect("first");
    let id = first["session_id"].as_str().expect("id");
    assert_eq!(first["status"], "waiting");
    assert_eq!(first["background"], true);
    for args in [
        vec!["stop", id, "-C", "other"],
        vec!["stop", "ask first"],
        vec!["stop", &id[..8]],
    ] {
        let out = project_command(dir, &args);
        assert!(!out.status.success(), "{args:?}: {out:?}");
    }
    assert!(sessions().iter().any(|row| row["status"] == "waiting"));
    let result = project_command(dir, &["stop", id]);
    assert!(result.status.success(), "{result:?}");
    assert!(String::from_utf8_lossy(&result.stdout).contains("Stopping"));
    let deadline = Instant::now() + Duration::from_secs(10);
    loop {
        let rows = sessions();
        assert!(
            rows.iter()
                .any(|r| r["title"] == "other work" && r["status"] == "running"),
            "{rows:?}"
        );
        if rows.iter().any(|r| {
            r["session_id"] == id
                && r["background"] == false
                && r["status"] != "waiting"
                && r["status"] != "running"
        }) {
            break;
        }
        assert!(Instant::now() < deadline, "{rows:?}");
        std::thread::sleep(Duration::from_millis(25));
    }
    assert!(!project_command(dir, &["stop", id]).status.success());
    app.keys(crate::ESC);
    app.gone("esc to interrupt");
    app.send("/attach");
    app.see("ask first");
    app.keys("\r");
    app.see("❯ ask first");
    assert!(!app.text().contains("wrong"), "{}", app.text());
    app.send("follow up");
    app.see("Another round");
    app.gone("esc to interrupt");
    app.send("/exit");
    assert!(app.ended());
    stop_host(app.dir.path());
}

/// The user may open the session list while a clipboard program still has
/// the image. The eventual result must stay in the originating draft.
#[cfg(target_os = "linux")]
#[test]
fn a_slow_clipboard_read_cannot_attach_an_image_to_another_conversation() {
    use std::os::unix::fs::PermissionsExt;
    let dir = tempfile::tempdir().expect("project");
    let (mut setup, _) = setup(dir.path());
    let cfg = config(dir.path());
    let mut text = std::fs::read_to_string(&cfg).expect("config");
    text.push_str("prompt = [\"image\"]\n");
    std::fs::write(cfg, text).expect("config");
    let helper = dir.path().join("wl-paste");
    std::fs::write(
        &helper,
        r#"#!/bin/sh
touch clipboard-started
for i in $(seq 1 500); do
  if test -f clipboard-go; then
    printf '\211PNG\r\n\032\n0000'
    touch clipboard-done
    exit 0
  fi
  sleep .02
done
exit 1
"#,
    )
    .expect("clipboard");
    std::fs::set_permissions(helper, std::fs::Permissions::from_mode(0o755)).expect("mode");
    setup.env.extend([
        ("WAYLAND_DISPLAY".into(), "test".into()),
        (
            "PATH".into(),
            format!("{}:/usr/bin:/bin", dir.path().display()),
        ),
    ]);
    let mut app = setup.args(&["--agent", "local:mock"]).start_bare(dir);
    let barrier = |app: &App, path: &str| {
        let deadline = Instant::now() + Duration::from_secs(5);
        while !app.dir.path().join(path).exists() {
            assert!(Instant::now() < deadline, "missing {path}: {}", app.text());
            std::thread::sleep(Duration::from_millis(15));
        }
    };
    app.see("Mock Fast");
    app.send("destination");
    app.see("Quick answer");
    app.gone("esc to interrupt");
    app.send("/new");
    app.gone("Quick answer");
    app.see("Mock Fast");
    app.send("origin");
    app.see("Quick answer");
    app.gone("esc to interrupt");
    app.keys("here only ");
    app.keys("\x16");
    barrier(&app, "clipboard-started");
    app.keys("\x1bs");
    app.see("destination");
    app.keys("destination\r");
    app.see("❯ destination");
    std::fs::write(app.dir.path().join("clipboard-go"), "").expect("release");
    barrier(&app, "clipboard-done");
    app.send("other question");
    app.until("other turn finished", |s| {
        s.contents().matches("Quick answer").count() == 2
    });
    assert!(!app.text().contains("[Image"), "{}", app.text());
    app.keys("\x1bs");
    app.see("origin");
    app.keys("origin\r");
    app.see("❯ here only [Image #1]");
    app.keys("\x15");
    app.send("/exit");
    assert!(app.ended());
    stop_host(app.dir.path());
}

/// Losing the agent keeps the conversation on screen: it says so, gives a
/// message back that could not be sent, and goes on when the agent returns.
#[test]
fn a_lost_agent_is_shown_and_an_unsent_message_returns_to_the_input() {
    let dir = tempfile::tempdir().expect("dir");
    let (setup, agent) = setup(dir.path());
    let broken = dir.path().join("broken");
    let script = format!(
        "[ ! -e '{}' ] || exit 1; echo $$ > '{}'; exec '{}' --scenario '{}'",
        broken.display(),
        dir.path().join("lost.pid").display(),
        mock_agent().display(),
        dir.path().join("host-scenario.json").display()
    );
    let command = serde_json::to_string(&["sh", "-c", &script]).expect("json");
    let text = format!("[[local.agents]]\nid = \"mock\"\nname = \"Mock\"\ncommand = {command}\n");
    std::fs::write(config(dir.path()), text).expect("config");
    let pid = dir.path().join("lost.pid");
    let mut app = setup.run(dir, &agent);
    app.see("Mock Fast");
    app.send("slow job");
    app.see("Working");
    std::thread::sleep(Duration::from_millis(300));
    std::fs::write(&broken, "").expect("broken");
    let pid = std::fs::read_to_string(pid).expect("pid");
    crate::harness::signal("KILL", pid.trim().parse().expect("pid"));
    app.see("so this turn was");
    app.see("Your next message resumes");
    // Killed from outside: nothing it wrote before is the reason.
    assert!(!app.text().contains("no state"), "{}", app.text());
    assert!(!app.text().contains("(code"), "{}", app.text());
    assert!(!app.text().contains("reason"), "{}", app.text());

    app.keys("please go on\r");
    app.see("message was not sent");
    app.until("the message in the input box", |screen| {
        crate::harness::cursor_row(screen).contains("please go on")
    });
    // The new process of the agent knows the conversation, as a real one.
    let index = std::fs::read(app.dir.path().join("config/host/sessions.json")).expect("index");
    let index = String::from_utf8(index).expect("text");
    let native = index.split("\"nativeId\":").nth(1).expect("native id");
    let native = native.split('"').nth(1).expect("native id");
    let mut known = scenario();
    known["sessions"] = json!([{"session_id": native, "cwd": app.dir.path()}]);
    std::fs::write(app.dir.path().join("host-scenario.json"), known.to_string()).expect("scenario");
    std::fs::remove_file(&broken).expect("repair");
    app.keys("\r");
    app.see("Quick answer");
    app.gone("Your next message resumes");
    app.send("/exit");
    assert!(app.ended(), "sub-next failed:\n{}", app.text());
    let dir = app.take_dir();
    stop_host(dir.path());
}
