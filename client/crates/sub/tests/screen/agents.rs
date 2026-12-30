//! `/agent`: switching to another agent of config.toml, through the Local
//! Host, with or without the conversation.

use std::process::Command;

use serde_json::{Value, json};

use crate::harness::{App, Setup, mock_agent};

/// A config with two mock agents, and the first agent's scenario.
fn setup(dir: &tempfile::TempDir) -> Setup {
    let config = dir.path().join("config");
    std::fs::create_dir_all(&config).expect("config dir");
    let second = dir.path().join("second.json");
    let scenario = json!({"turns": [
        {"match": "pineapple", "steps": [{"text": "Handed over"}]},
        {"match": "", "steps": [{"text": "Second here"}]},
    ]});
    std::fs::write(&second, scenario.to_string()).expect("scenario");
    let agent = |scenario: &std::path::Path| {
        let command = [
            mock_agent().display().to_string(),
            "--scenario".into(),
            scenario.display().to_string(),
        ];
        serde_json::to_string(&command).expect("json")
    };
    let text = format!(
        "[[local.agents]]\nid = \"second\"\nname = \"Second\"\ncommand = {}\n",
        agent(&second)
    );
    std::fs::write(config.join("config.toml"), text).expect("config");
    let mut setup =
        Setup::new(json!({"turns": [{"match": "", "steps": [{"text": "First here"}]}]}));
    setup.env = vec![
        ("HOME".into(), dir.path().display().to_string()),
        (
            "XDG_RUNTIME_DIR".into(),
            dir.path().join("run").display().to_string(),
        ),
    ];
    setup
}

/// Quits, which ends the agent's session, then stops the Local Host the
/// switch started.
fn stop_host(mut app: App) {
    app.send("/exit");
    assert!(app.ended(), "sub-next failed");
    let output = Command::new(env!("CARGO_BIN_EXE_sub-next"))
        .args(["host", "stop", "--config"])
        .arg(app.dir.path().join("config/config.toml"))
        .env("HOME", app.dir.path())
        .env("XDG_RUNTIME_DIR", app.dir.path().join("run"))
        .output()
        .expect("sub-next host stop");
    let text = String::from_utf8_lossy(&output.stderr);
    assert!(output.status.success(), "host stop: {text}");
}

fn switch(app: &mut App, handover: &str) {
    app.send("pineapple");
    app.see("First here");
    app.gone("esc to interrupt");
    app.send("/agent");
    app.see("Second");
    app.keys("Second");
    app.keys("\r");
    app.see("Hand over this conversation");
    app.keys(handover);
    app.keys("\r");
    if handover == "Hand" {
        app.see("Handoff preview · local · Second");
        app.see("Ctrl+Y confirm");
        app.keys(CONFIRM);
    }
    app.see("Switching to Second");
}

#[test]
fn agent_switches_and_hands_over_the_conversation() {
    let dir = tempfile::tempdir().expect("dir");
    let mut app = setup(&dir).start_in(dir);
    app.see("Mock Fast");
    switch(&mut app, "Hand");
    app.gone("First here");
    app.send("next question");
    app.see("Handed over");
    app.gone("pineapple");
    stop_host(app);
}

#[test]
fn agent_switches_without_the_conversation() {
    let dir = tempfile::tempdir().expect("dir");
    let mut app = setup(&dir).start_in(dir);
    app.see("Mock Fast");
    switch(&mut app, "fresh");
    app.send("next question");
    app.see("Second here");
    stop_host(app);
}

#[test]
fn agent_is_hidden_without_other_agents() {
    // No config, and the harness keeps agent programs off PATH.
    let setup = Setup::new(Value::Null);
    let mut app = setup.start();
    app.see("Mock Fast");
    app.keys("/");
    app.see("/settings");
    app.keys("agen");
    app.see("❯ /agen");
    std::thread::sleep(std::time::Duration::from_millis(300));
    assert!(!app.text().contains("/agent"), "{}", app.text());
}

/// A client killed outright must not leave its Host relay behind: the relay
/// would keep the session attached, and the Host would never stop or idle.
#[test]
fn a_killed_client_leaves_no_session_attached() {
    let dir = tempfile::tempdir().expect("dir");
    let mut app = setup(&dir).start_in(dir);
    app.see("Mock Fast");
    switch(&mut app, "fresh");
    app.send("next question");
    app.see("Second here");
    crate::harness::signal("KILL", app.pid());
    assert!(!app.ended(), "sub-next exited on its own");
    let start = std::time::Instant::now();
    loop {
        let output = Command::new(env!("CARGO_BIN_EXE_sub-next"))
            .args(["host", "stop", "--config"])
            .arg(app.dir.path().join("config/config.toml"))
            .env("HOME", app.dir.path())
            .env("XDG_RUNTIME_DIR", app.dir.path().join("run"))
            .output()
            .expect("sub-next host stop");
        if output.status.success() {
            break;
        }
        let text = String::from_utf8_lossy(&output.stderr);
        assert!(start.elapsed().as_secs() < 10, "host stop: {text}");
        std::thread::sleep(std::time::Duration::from_millis(200));
    }
}

const CONFIRM: &str = "\x19"; // Ctrl+Y

/// The old /agent handoff exported the entire Markdown transcript without
/// review, including secrets, tools and shell output.
#[test]
fn handoff_never_sends_thoughts_commands_tool_payloads_or_secret_lines() {
    let dir = tempfile::tempdir().expect("dir");
    let mut setup = setup(&dir);
    setup.scenario = json!({"turns": [
        {"match":"", "steps":[
            {"thought":"hidden-analysis"},
            {"update":{"sessionUpdate":"tool_call","toolCallId":"tt","title":"raw-tool-call",
                       "status":"completed","rawInput":{"contents":"tool-argument"},
                       "content":[{"type":"content","content":{"type":"text","text":"tool-result"}}]}},
            {"text":"First here\nAuthorization: Bearer auth-value\n\n```sh\necho risky-command\n```"}
        ]}
    ]});
    let private = [
        "login-value",
        "hidden-analysis",
        "raw-tool-call",
        "tool-argument",
        "tool-result",
        "auth-value",
        "risky-command",
        "shell-payload",
    ];
    let mut turns: Vec<_> = private
        .iter()
        .map(|s| {
            json!({
                "match":s, "steps":[{"text":"Private data was sent"}]
            })
        })
        .collect();
    turns.extend([
        json!({"match":"pineapple","steps":[{"text":"Only public context"}]}),
        json!({"match":"","steps":[{"text":"No handoff data"}]}),
    ]);
    std::fs::write(
        dir.path().join("second.json"),
        json!({"turns":turns}).to_string(),
    )
    .expect("scenario");
    let mut app = setup.start_in(dir);
    app.see("Mock Fast");
    app.send("!echo shell-payload");
    app.see("output goes with your next message");
    app.send("pineapple");
    app.see("First here");
    app.gone("esc to interrupt");
    app.send("password=login-value");
    app.until("second reply", |screen| {
        screen.contents().matches("First here").count() == 2
    });
    app.gone("esc to interrupt");
    app.send("/agent");
    app.see("Second");
    app.keys("Second\r");
    app.see("Hand over this conversation");
    app.keys("hand\r");
    app.see("Handoff preview");
    let text = app.text();
    let preview = text.split_once("Handoff preview").expect("preview").1;
    assert!(
        preview.contains("pineapple") && preview.contains("First here"),
        "{preview}"
    );
    for value in private {
        assert!(!preview.contains(value), "{value} found in {preview}");
    }
    app.keys(CONFIRM);
    app.see("Switching to Second");
    app.send("take over");
    app.see("Only public context");
    app.send("continue");
    app.see("No handoff data");
    stop_host(app);
}

#[test]
fn handoff_requires_review_and_preserves_the_source_on_cancel() {
    let dir = tempfile::tempdir().expect("dir");
    let mut setup = setup(&dir);
    setup.rows = 12;
    setup.columns = 80;
    setup.scenario = json!({"turns":[{"match":"","steps":[{"text":format!(
        "{}endnote", "a long reply ".repeat(65)
    )}]}]});
    let mut app = setup.start_in(dir);
    app.see("Mock Fast");
    app.send("pineapple");
    app.see("endnote");
    app.gone("esc to interrupt");
    app.send("/handoff");
    app.see("Hand off to");
    app.keys("Second\r");
    app.see("Handoff preview");
    app.see("Original request");
    // Ordinary Enter from opening the chooser cannot authorize a handoff.
    app.keys("\r");
    app.keys(crate::PAGE_DOWN);
    app.gone("Original request");
    app.keys("\x1b[F");
    app.see("endnote");
    app.keys(crate::ESC);
    app.gone("Handoff preview");
    app.send("/agent");
    app.see("Second");
    app.keys("Second\r");
    app.see("Start fresh");
    app.keys("\r");
    app.see("Switching to Second");
    app.send("do not use previous notes");
    app.see("Second here");
    stop_host(app);
}

#[test]
fn handoff_waits_for_a_turn_boundary() {
    let dir = tempfile::tempdir().expect("dir");
    let mut setup = setup(&dir);
    setup.scenario =
        json!({"turns":[{"match":"","steps":[{"text":"In progress"}, {"wait_for_cancel":true}]}]});
    let mut app = setup.start_in(dir);
    app.see("Mock Fast");
    app.send("check");
    app.see("In progress");
    app.send("/handoff");
    app.see("Finish this turn");
    app.see("esc to interrupt");
    app.keys(crate::ESC);
    app.gone("esc to interrupt");
    app.send("/exit");
    assert!(app.ended());
}

/// Local fixture programs stand in for the ACP peers. This checks routing
/// and isolation, without needing a subscription or invoking either vendor.
#[test]
fn handoff_round_trip_preserves_each_agent_identity_and_only_current_notes() {
    let dir = tempfile::tempdir().expect("dir");
    let setup = setup(&dir);
    let mut config = String::new();
    for (id, turns) in [
        (
            "claude",
            json!([
                {"match":"from-codex","steps":[{"text":"Claude received Codex notes"}]},
                {"match":"","steps":[{"text":"from-claude"}]}
            ]),
        ),
        (
            "codex",
            json!([
                {"match":"from-claude","steps":[{"text":"from-codex"}]},
                {"match":"","steps":[{"text":"No context"}]}
            ]),
        ),
    ] {
        let path = dir.path().join(format!("{id}.json"));
        std::fs::write(&path, json!({"turns":turns}).to_string()).expect("scenario");
        let command =
            serde_json::to_string(&[mock_agent(), "--scenario".into(), path]).expect("json");
        config.push_str(&format!(
            "[[local.agents]]\nid = {id:?}\nname = {id:?}\ncommand = {command}\n"
        ));
    }
    std::fs::write(dir.path().join("config/config.toml"), config).expect("config");
    let mut app = setup.start_bare(dir);
    app.see("claude");
    app.keys("claude\r");
    app.see("Mock Fast");
    app.send("build the feature");
    app.see("from-claude");
    app.gone("esc to interrupt");
    for (id, context, reply) in [
        ("codex", "from-claude", "from-codex"),
        ("claude", "from-codex", "Claude received Codex notes"),
    ] {
        app.send("/handoff");
        app.see("Hand off to");
        app.see(id);
        app.keys("\r");
        app.see(&format!("Handoff preview · local · {id}"));
        app.see(&format!("Assistant · {context}"));
        app.keys(CONFIRM);
        app.see(&format!("Switching to {id}"));
        app.send("continue");
        app.see(reply);
        app.gone("esc to interrupt");
        assert!(
            !app.text().contains(context),
            "notes echoed: {}",
            app.text()
        );
    }
    stop_host(app);
}

/// The excerpts leave most of a conversation out. The Host writes it down in
/// full, and the next agent is told where.
#[test]
fn handoff_tells_the_next_agent_where_the_conversations_are() {
    let dir = tempfile::tempdir().expect("dir");
    let mut setup = setup(&dir);
    setup.columns = 110;
    let third = dir.path().join("third.json");
    let scenario = json!({"turns": [
        {"match": "current.md", "steps": [{"text": "Knows the folder"}]},
        {"match": "", "steps": [{"text": "No folder"}]},
    ]});
    std::fs::write(&third, scenario.to_string()).expect("scenario");
    let command = serde_json::to_string(&[mock_agent(), "--scenario".into(), third]).expect("json");
    let config = dir.path().join("config/config.toml");
    let mut text = std::fs::read_to_string(&config).expect("config");
    text.push_str(&format!(
        "[[local.agents]]\nid = \"third\"\nname = \"Third\"\ncommand = {command}\n"
    ));
    std::fs::write(&config, text).expect("config");

    let mut app = setup.start_in(dir);
    app.see("Mock Fast");
    switch(&mut app, "fresh");
    app.send("mango plan");
    app.see("Second here");
    app.gone("esc to interrupt");
    app.send("/new");
    app.gone("mango plan");
    app.send("papaya plan");
    app.see("Second here");
    app.gone("esc to interrupt");
    app.send("/handoff");
    app.see("Hand off to");
    app.keys("Third\r");
    app.see("Handoff preview · local · Third");
    app.see("Tab this conversation only");
    app.keys("\x1b[F");
    app.see("current.md");
    app.keys("\t");
    app.see("Tab add earlier ones");
    app.keys(CONFIRM);
    app.see("Switching to Third");
    app.send("take over");
    app.see("Knows the folder");

    let mut folders: Vec<Vec<String>> =
        std::fs::read_dir(app.dir.path().join("state/sub2agent/handoff"))
            .expect("folders")
            .map(|folder| {
                std::fs::read_dir(folder.expect("folder").path())
                    .expect("files")
                    .map(|file| std::fs::read_to_string(file.expect("file").path()).expect("text"))
                    .collect()
            })
            .collect();
    folders.sort_by_key(Vec::len);
    assert_eq!(folders.len(), 2, "one for each preview");
    for folder in &folders {
        assert!(
            folder
                .iter()
                .any(|text| text.contains("## User\n\npapaya plan"))
        );
    }
    let mango = |folder: &[String]| folder.iter().any(|text| text.contains("mango plan"));
    assert!(!mango(&folders[0]), "{:?}", folders[0]);
    stop_host(app);
}
