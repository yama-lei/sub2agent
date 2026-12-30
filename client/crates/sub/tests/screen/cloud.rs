//! The server's agents in `/agent`, bare `sub-next` and `/status`, against
//! the real `sub2agentd` on loopback.

use std::process::Command;

use serde_json::json;

use crate::harness::{App, Setup, mock_agent};
use crate::server::{self, Agent, Server};

/// A cloud agent that says who it is.
const CLOUD_AGENT: &str = r#"
import json, sys
name = sys.argv[0].rsplit("/", 1)[-1]
def send(o):
    sys.stdout.write(json.dumps(o) + "\n"); sys.stdout.flush()
for line in sys.stdin:
    m = json.loads(line)
    meth, mid = m.get("method"), m.get("id")
    if meth == "initialize":
        send({"jsonrpc":"2.0","id":mid,"result":{"protocolVersion":1,"agentCapabilities":{}}})
    elif meth == "session/new":
        send({"jsonrpc":"2.0","id":mid,"result":{"sessionId":"c1"}})
    elif meth == "session/prompt":
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"c1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Cloud " + name + " here"}}}})
        send({"jsonrpc":"2.0","id":mid,"result":{"stopReason":"end_turn"}})
    elif mid is not None and meth is not None:
        send({"jsonrpc":"2.0","id":mid,"error":{"code":-32601,"message":"no"}})
"#;

/// claude and codex on the server; codex has no account ready.
fn server() -> Option<Server> {
    let agents = ["claude", "codex"].map(|name| Agent {
        name,
        script: CLOUD_AGENT,
        acp: true,
    });
    let server = Server::start(&agents)?;
    let output = Command::new(server::binary()?)
        .args(["account", "disable", "--config"])
        .arg(server.path("server.toml"))
        .arg("codex-1")
        .env("HOME", server.path("server-home"))
        .output()
        .expect("sub2agentd account disable");
    assert!(output.status.success(), "{output:?}");
    Some(server)
}

/// config.toml with the server, its key and one local agent.
fn setup(dir: &tempfile::TempDir, server: &str, key: &str) -> Setup {
    let config = dir.path().join("config");
    std::fs::create_dir_all(&config).expect("config dir");
    let local = serde_json::to_string(&[mock_agent().display().to_string()]).expect("json");
    let text = format!(
        "server = {server:?}\ntoken = {key:?}\n\
         [[local.agents]]\nid = \"second\"\nname = \"Second\"\ncommand = {local}\n"
    );
    std::fs::write(config.join("config.toml"), text).expect("config");
    let mut setup =
        Setup::new(json!({"turns": [{"match": "", "steps": [{"text": "Local here"}]}]}));
    setup.env = vec![
        ("HOME".into(), dir.path().display().to_string()),
        (
            "XDG_RUNTIME_DIR".into(),
            dir.path().join("run").display().to_string(),
        ),
    ];
    setup
}

/// Never an account's name or the user's email.
fn assert_private(app: &App) {
    let text = app.text();
    for private in ["claude-1", "codex-1", "tester@example.com"] {
        assert!(!text.contains(private), "{private} shown: {text}");
    }
}

#[test]
fn agent_lists_the_servers_agents_and_why_one_cannot_start() {
    let Some(server) = server() else { return };
    let dir = tempfile::tempdir().expect("dir");
    let mut app = setup(&dir, &server.url, &server.key).start_in(dir);
    app.see("Mock Fast");
    app.send("/agent");
    app.see("codex");
    app.see("cloud · no account ready");
    app.see("Second");
    app.see("local");
    assert_private(&app);
    app.see("cloud · not allowed for your key");
    // Those that can start come first, config.toml's default on top.
    app.with(|screen| {
        let rows = crate::harness::rows(screen);
        let at = |name: &str| rows.find(name).expect(name);
        assert!(
            at("claude") < at("Second") && at("Second") < at("codex"),
            "{rows}"
        );
    });
    app.keys("codex");
    app.keys("\r");
    app.see("codex cannot start: no account ready");
    app.keys(&"\x7f".repeat(5));
    app.keys("claude");
    app.keys("\r");
    app.see("Switching to claude");
    app.send("hello");
    app.see("Cloud claude here");
    assert_private(&app);
    app.send("/exit");
    assert!(app.ended(), "sub-next failed");
}

#[test]
fn agent_says_why_there_are_no_cloud_agents() {
    // Nothing listens on port 1.
    let dir = tempfile::tempdir().expect("dir");
    let mut app = setup(&dir, "ws://127.0.0.1:1", "sub_k_unused").start_in(dir);
    app.see("Mock Fast");
    app.send("/agent");
    app.see("Second");
    app.see("No cloud agents:");
    app.keys("\x1b");
    app.send("/exit");
    assert!(app.ended(), "sub-next failed");
}

#[test]
fn bare_sub_next_starts_with_the_agent_list() {
    let Some(server) = server() else { return };
    let dir = tempfile::tempdir().expect("dir");
    let mut app = setup(&dir, &server.url, &server.key).start_bare(dir);
    app.see("Agent");
    app.see("cloud · no account ready");
    // config.toml's default, claude, comes first.
    app.keys("\r");
    app.send("hello");
    app.see("Cloud claude here");
    assert_private(&app);
    app.send("/exit");
    assert!(app.ended(), "sub-next failed");
}

#[test]
fn bare_sub_next_says_what_to_do_when_nothing_can_start() {
    let dir = tempfile::tempdir().expect("dir");
    let mut setup = Setup::new(serde_json::Value::Null);
    setup.env = vec![("HOME".into(), dir.path().display().to_string())];
    let mut app = setup.start_bare(dir);
    app.see("No agent can start here");
    app.keys("\x1b");
    app.see("sub login");
    app.keys("\x03");
    app.keys("\x03");
    assert!(app.ended(), "sub-next failed");
}

/// A new user could not see the product before setting an agent up.
#[test]
fn first_run_plays_a_demo_that_touches_nothing() {
    let dir = tempfile::tempdir().expect("dir");
    let mut setup = Setup::new(serde_json::Value::Null);
    setup.env = vec![("HOME".into(), dir.path().display().to_string())];
    setup.rows = 40;
    let mut app = setup.start_bare(dir);
    app.see("Try the demo");
    app.keys("demo\r");
    app.send("hello");
    app.see("Allow once");
    std::thread::sleep(std::time::Duration::from_millis(900));
    app.keys("1");
    app.see("No file was read or changed");
    assert!(!app.dir.path().join("src").exists());
    app.send("/exit");
    assert!(app.ended(), "sub-next failed");
}

/// The first screen of a new user offered nothing but Esc.
#[test]
fn first_run_offers_to_connect_and_says_how_to_install_an_agent() {
    let dir = tempfile::tempdir().expect("dir");
    let mut setup = Setup::new(serde_json::Value::Null);
    setup.env = vec![("HOME".into(), dir.path().display().to_string())];
    let mut app = setup.start_bare(dir);
    app.see("Connect to a server");
    app.see("codex is not installed");
    app.keys("\r");
    app.see("default_agent");
    // Leaving the settings goes on where the user was.
    app.keys(crate::ESC);
    app.see("Connect to a server");
    app.keys("codex\r");
    app.see("Codex cannot start");
    app.see("npm install -g @openai/codex");
}

#[test]
fn status_shows_the_server_and_the_key() {
    let Some(server) = server() else { return };
    let dir = tempfile::tempdir().expect("dir");
    let mut app = setup(&dir, &server.url, &server.key).start_in(dir);
    app.see("Mock Fast");
    app.send("/status");
    app.see(&server.url);
    app.see("Reachable");
    app.see("tester");
    app.see("valid");
    assert_private(&app);
    assert!(!app.text().contains(&server.key), "key shown");
}

#[test]
fn status_says_when_the_server_does_not_answer() {
    let dir = tempfile::tempdir().expect("dir");
    let mut app = setup(&dir, "ws://127.0.0.1:1", "sub_k_unused").start_in(dir);
    app.see("Mock Fast");
    app.send("/status");
    app.see("no: ");
    assert!(!app.text().contains("sub_k_unused"), "key shown");
}

#[test]
fn initial_picker_can_discover_a_new_sign_in_without_restarting() {
    let Some(server) = server() else { return };
    let dir = tempfile::tempdir().expect("dir");
    let mut app = setup(&dir, "", "").start_bare(dir);
    app.see("Local agents only");
    app.keys(crate::ESC);
    app.send("/settings");
    app.see("default_agent");
    // A simultaneous `sub init` completed while this window was open.
    let path = app.dir.path().join("config/config.toml");
    let text = std::fs::read_to_string(&path).expect("config");
    std::fs::write(
        &path,
        text.replacen("server = \"\"", &format!("server = {:?}", server.url), 1)
            .replacen("token = \"\"", &format!("token = {:?}", server.key), 1),
    )
    .expect("updated config");
    app.keys(crate::ESC);
    app.send("/agent");
    app.see("cloud · no account ready");
    app.keys("claude\r");
    app.send("hello");
    app.see("Cloud claude here");
    app.send("/exit");
    assert!(app.ended());
}

#[test]
fn malformed_launch_credentials_do_not_appear_in_execution_errors() {
    let private = "DUMMY_SENSITIVE_ARGUMENT";
    let app = App::start(
        tempfile::tempdir().expect("dir"),
        &["/no/such/agent".into(), "--token".into(), private.into()],
        100,
        24,
    );
    app.see("failed to start agent");
    assert!(!app.text().contains(private), "{}", app.text());
}

/// Opens the launcher with the mock agent under `id` and starts it.
fn open_as(id: &str, env: &[(&str, &str)]) -> App {
    let dir = tempfile::tempdir().expect("dir");
    let config = dir.path().join("config");
    std::fs::create_dir_all(&config).expect("config dir");
    let command = serde_json::to_string(&[crate::harness::mock_agent().display().to_string()])
        .expect("command");
    let text =
        format!("[[local.agents]]\nid = {id:?}\nname = \"Mock agent\"\ncommand = {command}\n");
    std::fs::write(config.join("config.toml"), text).expect("config");
    let mut setup = Setup::new(serde_json::Value::Null);
    setup.env = vec![
        ("HOME".into(), dir.path().display().to_string()),
        (
            "XDG_RUNTIME_DIR".into(),
            dir.path().join("run").display().to_string(),
        ),
    ];
    let more = env
        .iter()
        .map(|(key, value)| (key.to_string(), value.to_string()));
    setup.env.extend(more);
    let mut app = setup.start_bare(dir);
    // Nothing plays or covers the launcher, and no agent has a logo yet.
    app.see("◈ sub");
    app.see("Mock agent");
    app.keys("Mock agent");
    app.see("search: Mock agent");
    app.keys("\r");
    app.see("Mock agent · local");
    app
}

#[test]
fn the_header_shows_the_logo_of_the_agent_in_use() {
    for (id, logo) in [
        ("claude", [" ▐▛███▜▌   sub", "▝▜█████▛▘  Local", "  ▘▘ ▝▝"]),
        ("codex", [" ▗▄██▄▖   sub", "▐█ >_ █▌  Local", " ▝▀██▀▘"]),
        ("agy", ["   ▟█▙     sub", "  ▟█▀█▙    Local", "▗▟▛   ▜▙▖"]),
        ("omp", ["████████  sub", " ██  ██   Local", " ▀▀  ██"]),
    ] {
        let app = open_as(id, &[]);
        for row in logo {
            app.see(row);
        }
        // Its name stands there too, not that of the Host in between.
        app.see("sub  /  Mock agent");
        assert!(
            !app.text().contains("sub2agent Local Host"),
            "{}",
            app.text()
        );
    }
}

/// Herdr picks the icon by the reported name, so it has to be the agent's
/// name in Herdr's own table and not always ours.
#[test]
fn herdr_shows_the_agent_in_use_and_not_sub2agent() {
    for (id, name) in [
        ("claude", "claude"),
        ("codex", "codex"),
        ("agy", "antigravity"),
        ("oh-my-pi", "omp"),
        ("pi", "pi"),
        ("gemini", "gemini"),
        ("opencode", "opencode"),
    ] {
        let mut app = open_as(id, &[("HC_TERMINAL_ID", "t1")]);
        app.wait_for_report(&format!("state=idle:app={name}"));
        // No agent was in use yet while the launcher was open.
        assert_eq!(
            app.seen(|s| s.reports.first().cloned()).as_deref(),
            Some("state=idle:app=sub2agent")
        );
        app.send("hello");
        app.wait_for_report(&format!("state=done:app={name}"));
    }
}

/// A name from the configuration is not a protocol word: it is never sent.
#[test]
fn herdr_is_not_told_the_name_of_an_unknown_agent() {
    let mut app = open_as("my-private-agent", &[("HC_TERMINAL_ID", "t1")]);
    app.send("hello");
    app.wait_for_report("state=done:app=sub2agent");
    let reports = app.seen(|s| s.reports.clone());
    assert!(
        reports.iter().all(|r| r.ends_with(":app=sub2agent")),
        "{reports:?}"
    );
}

#[test]
fn a_logo_keeps_its_shape_without_colour_and_an_unknown_agent_has_none() {
    let app = open_as("claude", &[("NO_COLOR", "1")]);
    app.see("▝▜█████▛▘  Local");
    let app = open_as("demo", &[]);
    app.see("◈ sub");
}

/// An agy on PATH needs no configuration: the launcher lists it and starts
/// it as its own ACP server, `agy acp`.
#[test]
fn an_agy_on_path_is_listed_and_runs_its_own_acp_server() {
    use std::os::unix::fs::PermissionsExt;
    let dir = tempfile::tempdir().expect("dir");
    let bin = dir.path().join("bin");
    std::fs::create_dir_all(&bin).expect("bin dir");
    std::fs::create_dir_all(dir.path().join("config")).expect("config dir");
    std::fs::write(dir.path().join("config/config.toml"), "").expect("config");
    let agy = bin.join("agy");
    let script = format!(
        "#!/bin/sh\n[ \"$*\" = acp ] || exit 64\nexec '{}'\n",
        mock_agent().display()
    );
    std::fs::write(&agy, script).expect("agy");
    std::fs::set_permissions(&agy, std::fs::Permissions::from_mode(0o755)).expect("mode");
    let path = std::env::join_paths(
        std::iter::once(bin).chain(std::env::split_paths(&crate::harness::path_without_agents())),
    )
    .expect("PATH");
    let mut setup = Setup::new(serde_json::Value::Null);
    setup.env = vec![
        ("HOME".into(), dir.path().display().to_string()),
        (
            "XDG_RUNTIME_DIR".into(),
            dir.path().join("run").display().to_string(),
        ),
        ("PATH".into(), path.to_string_lossy().into_owned()),
    ];
    let mut app = setup.start_bare(dir);
    app.see("Antigravity");
    app.keys("Antigravity");
    app.see("search: Antigravity");
    app.keys("\r");
    app.see("Antigravity · local");
    app.send("hello");
    app.see("You said: hello");
}

/// A cloud agent whose conversations differ, and which loads them unless
/// `LOADS` is False, as agy's do not.
const KEEPS: &str = r#"
import json, os, sys
sid = "c-" + str(os.getpid())
def send(o):
    sys.stdout.write(json.dumps(dict(o, jsonrpc="2.0")) + "\n"); sys.stdout.flush()
def say(text):
    send({"method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":text}}}})
for line in sys.stdin:
    m = json.loads(line)
    meth, mid = m.get("method"), m.get("id")
    if meth == "initialize":
        send({"id":mid,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":LOADS}}})
    elif meth == "session/new":
        send({"id":mid,"result":{"sessionId":sid}})
    elif meth == "session/load":
        sid = m["params"]["sessionId"]
        say("History of " + sid)
        send({"id":mid,"result":{}})
    elif meth == "session/prompt":
        text = m["params"]["prompt"][-1]["text"]
        say("Heard " + text)
        send({"id":mid,"result":{"stopReason":"end_turn"}})
    elif mid is not None and meth is not None:
        send({"id":mid,"error":{"code":-32601,"message":"no"}})
"#;

/// The interface on a server whose only account takes one session.
fn one_slot(loads: bool) -> Option<(Server, App)> {
    let script = KEEPS.replace("LOADS", if loads { "True" } else { "False" });
    let agent = Agent {
        name: "claude",
        script: &script,
        acp: true,
    };
    let server = Server::start_slots(&[agent], "8m", "2s", "none", "", 1)?;
    let dir = tempfile::tempdir().expect("dir");
    let mut app = setup(&dir, &server.url, &server.key).start_bare(dir);
    // The server's agents arrive after the local ones.
    app.until("the cloud agent", |screen| {
        let rows = crate::harness::rows(screen);
        rows.lines()
            .any(|r| r.contains("claude") && r.contains("cloud"))
    });
    app.keys("\r");
    app.send("alpha");
    app.see("Heard alpha");
    Some((server, app))
}

/// Switching conversations hung for minutes: the new one waited for the
/// account that the one being left kept until the new one was there.
#[test]
fn switching_does_not_wait_for_the_account_of_the_conversation_it_leaves() {
    let Some((_server, mut app)) = one_slot(true) else {
        return;
    };
    app.send("/clear");
    app.gone("Heard alpha");
    app.send("beta");
    app.see("Heard beta");
    // And back to the first one.
    app.send("/resume");
    app.see("cloud:claude · ");
    app.keys("alpha");
    app.see("1 of 2");
    // It had finished its turn; losing its account did not interrupt it.
    app.see("completed · cloud:claude");
    app.keys("\r");
    // Its text is still here; the agent comes back with the next message.
    app.see("Heard alpha");
    app.see("Your next message resumes it.");
    app.send("gamma");
    app.see("Heard gamma");
    app.send("/exit");
    assert!(app.ended(), "sub-next failed");
}

/// agy opens no earlier conversation in the cloud. Trying must neither wait
/// for an account nor cost the conversation that is open.
#[test]
fn a_conversation_that_cannot_come_back_does_not_cost_the_open_one() {
    let Some((_server, mut app)) = one_slot(false) else {
        return;
    };
    app.send("/clear");
    app.gone("Heard alpha");
    app.send("beta");
    app.see("Heard beta");
    app.send("/resume");
    app.see("cloud:claude · ");
    app.keys("alpha");
    app.see("1 of 2");
    app.keys("\r");
    app.see("cannot load earlier");
    app.send("gamma");
    app.see("Heard gamma");
    app.send("/exit");
    assert!(app.ended(), "sub-next failed");
}
