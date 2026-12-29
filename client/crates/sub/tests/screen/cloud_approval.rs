//! Real cloud screens in a shared workspace. Only the vendor CLIs are scripted.

use std::process::Command;
use std::sync::atomic::Ordering;
use std::time::Duration;

use crate::harness::{App, Setup};
use crate::server::{Agent, Server};

#[allow(dead_code, clippy::unwrap_used)]
#[path = "../native/relay.rs"]
mod relay;

// Deliberately reuse the same request and tool IDs on
// both processes. Only the Host knows which session owns each approval.
const ASK: &str = r#"
import json, subprocess, sys, uuid
sid = str(uuid.uuid4())

def send(o):
    print(json.dumps(dict(o, jsonrpc="2.0")), flush=True)

for line in sys.stdin:
    m = json.loads(line)
    method, mid = m.get("method"), m.get("id")
    if method == "initialize":
        send({"id":mid,"result":{"protocolVersion":1,"agentCapabilities":{}}})
    elif method == "session/new":
        shim = m["params"]["mcpServers"][0]
        run = [shim["command"]] + shim["args"]
        send({"id":mid,"result":{"sessionId":sid}})
    elif method == "session/prompt":
        job = m["params"]["prompt"][0]["text"]
        assert job in ("first","second")
        send({"id":"ask","method":"session/request_permission","params":{
            "sessionId":sid,"toolCall":{"toolCallId":"t","title":"Write "+job+".txt","kind":"edit"},
            "options":[{"optionId":"yes","kind":"allow_once","name":"Allow once"},
                       {"optionId":"no","kind":"reject_once","name":"Deny"}]}})
        reply = json.loads(sys.stdin.readline())
        outcome = reply["result"]["outcome"]["optionId"]
        if outcome == "yes":
            with subprocess.Popen(run, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as p:
                def rpc(i, method, params):
                    print(json.dumps({"jsonrpc":"2.0","id":i,"method":method,"params":params}),
                          file=p.stdin, flush=True)
                    return json.loads(p.stdout.readline())["result"]
                rpc(1, "initialize", {})
                result = rpc(2, "tools/call", {"name":"Write","arguments":{
                    "file_path":job+".txt", "content":job}})
                assert not result.get("isError"),result
        send({"method":"session/update","params":{"sessionId":sid,"update":
            {"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":job+" chose "+outcome}}}})
        send({"id":mid,"result":{"stopReason":"end_turn"}})
"#;

async fn sandbox(agents: &[Agent<'_>]) -> Option<(Server, relay::Relay, tempfile::TempDir)> {
    let ready = Command::new("bwrap")
        .args([
            "--unshare-all",
            "--die-with-parent",
            "--ro-bind",
            "/usr",
            "/usr",
            "--symlink",
            "usr/bin",
            "/bin",
            "--symlink",
            "usr/lib",
            "/lib",
            "--symlink",
            "usr/lib64",
            "/lib64",
            "/bin/true",
        ])
        .status();
    if !ready.is_ok_and(|s| s.success()) {
        eprintln!("bwrap unavailable, skipping sandboxed cloud PTY exercise");
        return None;
    }
    let server = Server::start_with_engine(agents, "8m", "2s", "bwrap")?;
    let (relay, ca) = relay::Relay::start_tls(&server.address).await;
    let dir = tempfile::tempdir().expect("home");
    let mut config = server.config();
    let port = relay.address.split(':').nth(1).expect("port");
    config.server = format!("wss://localhost:{port}");
    sub_wire::config::write_client(&dir.path().join("config/config.toml"), &config)
        .expect("config");
    let ca_path = dir.path().join("ca.pem");
    std::fs::write(&ca_path, ca).expect("test CA");
    Some((server, relay, dir))
}

fn start(dir: tempfile::TempDir) -> App {
    let mut setup = Setup::new(serde_json::Value::Null).args(&["--agent", "claude"]);
    setup.env = vec![
        ("HOME".into(), dir.path().display().to_string()),
        (
            "XDG_RUNTIME_DIR".into(),
            dir.path().join("run").display().to_string(),
        ),
        ("NO_PROXY".into(), "*".into()),
        (
            "SSL_CERT_FILE".into(),
            dir.path().join("ca.pem").display().to_string(),
        ),
    ];
    setup.start_bare(dir)
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn two_cloud_sessions_keep_approval_scope_after_exit_and_reattach() {
    let agent = Agent {
        name: "claude",
        script: ASK,
        acp: true,
    };
    let Some((_server, relay, dir)) = sandbox(&[agent]).await else {
        return;
    };
    let mut first = start(dir);
    first.see("claude · cloud");
    first.send("first");
    first.question("Write first.txt");
    first.keys(&crate::CTRL_D.repeat(2));
    first.see("Continue in background");
    first.keys("background\r");
    assert!(first.ended(), "{}", first.text());
    first.assert_restored();
    let dir = first.take_dir();
    drop(first);
    let mut second = start(dir);
    second.see("claude · cloud");
    second.send("second");
    second.question("Write second.txt");
    assert!(
        !second.text().contains("Write first.txt"),
        "{}",
        second.text()
    );
    second.keys("1");
    second.see("second chose yes");
    assert_eq!(
        std::fs::read_to_string(second.dir.path().join("second.txt")).expect("approved file"),
        "second"
    );
    assert!(!second.dir.path().join("first.txt").exists());
    second.gone("esc to interrupt");
    second.send("/attach");
    second.see("waiting");
    second.see("cloud:claude");
    second.keys("\r");
    second.question("Write first.txt");
    second.keys("2");
    second.see("first chose no");
    assert!(!second.dir.path().join("first.txt").exists());
    assert_eq!(
        relay.connections.load(Ordering::SeqCst),
        2,
        "reattach must not restart the cloud harness"
    );
    second.gone("esc to interrupt");
    second.send("/exit");
    assert!(second.ended());
    second.assert_restored();
    crate::host::stop_host(second.dir.path());
}

// Exercise both actual server drivers. Each process counts its own turns, so
// joining a fresh process or resending a prompt cannot pass as a reattach.
const HANDOFF: &str = r#"
import json, sys, uuid
sid, count = str(uuid.uuid4()), 0
codex = "app-server" in sys.argv

def send(o):
    print(json.dumps(dict(o, jsonrpc="2.0")), flush=True)

def answer(text):
    if count == 2 and text == "one more turn":
        return "Codex continued" if codex else "Claude continued"
    if count != 1:
        return "Unexpected prompt replay"
    if not codex and text == "design migration":
        return "Plan ready\nAuthorization: Bearer fixture-only"
    if text.count("Handoff notes from another session.") != 1 or "fixture-only" in text:
        return "Invalid handoff"
    if codex and text.endswith("implement plan") and text.count("Plan ready") == 1:
        if text.count("design migration") == 1:
            return "Tests written"
    if not codex and text.endswith("finish review") and text.count("Tests written") == 1:
        if text.count("implement plan") == 1 and "Plan ready" not in text and "design migration" not in text:
            return "Review done"
    return "Wrong destination or context"

for line in sys.stdin:
    m = json.loads(line)
    method, mid, p = m.get("method"), m.get("id"), m.get("params", {})
    if method == "initialize":
        init = {} if codex else {"protocolVersion":1, "agentCapabilities":{}}
        send({"id":mid,"result":init})
    elif method == "session/new" and not codex:
        send({"id":mid,"result":{"sessionId":sid}})
    elif method == "thread/start" and codex:
        send({"id":mid,"result":{"thread":{"id":sid}}})
    elif method == "session/prompt" and not codex:
        count += 1
        reply = answer("".join(block["text"] for block in p["prompt"]))
        send({"method":"session/update","params":{"sessionId":sid,"update":
            {"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":reply}}}})
        send({"id":mid,"result":{"stopReason":"end_turn"}})
    elif method == "turn/start" and codex:
        count += 1
        reply = answer("".join(block["text"] for block in p["input"]))
        turn = str(count)
        send({"id":mid,"result":{"turn":{"id":turn}}})
        send({"method":"item/agentMessage/delta","params":{
            "threadId":sid,"turnId":turn,"itemId":"answer","delta":reply}})
        send({"method":"turn/completed","params":{
            "threadId":sid,"turn":{"id":turn,"status":"completed"}}})
"#;

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn cloud_handoff_in_both_directions_preserves_the_original_sessions_without_replay() {
    let agents = ["claude", "codex"].map(|name| Agent {
        name,
        script: HANDOFF,
        acp: true,
    });
    let Some((_server, relay, dir)) = sandbox(&agents).await else {
        return;
    };
    let mut app = start(dir);
    app.see("claude · cloud");
    app.send("design migration");
    app.see("Plan ready");
    for (target, notes, prompt, answer) in [
        ("codex", "Plan ready", "implement plan", "Tests written"),
        ("claude", "Tests written", "finish review", "Review done"),
    ] {
        app.gone("esc to interrupt");
        app.send("/handoff");
        app.see("Hand off to");
        app.see(target);
        app.keys(&format!("{target}\r"));
        app.see(&format!("Handoff preview · cloud · {target}"));
        app.see(&format!("Assistant · {notes}"));
        app.see("Ctrl+Y confirm");
        let screen = app.text();
        let (_, preview) = screen.split_once("Handoff preview").expect("preview");
        assert!(!preview.contains("fixture-only"), "{preview}");
        app.keys("\x19"); // Ctrl+Y
        app.see(&format!("{target} · cloud"));
        app.send(prompt);
        app.see(answer);
        app.gone(notes);
    }
    let before = relay.connections.load(Ordering::SeqCst);
    let mut replays = Vec::new();
    for (agent, title, prior, reply) in [
        (
            "codex",
            "implement plan",
            "Tests written",
            "Codex continued",
        ),
        (
            "claude",
            "design migration",
            "Plan ready",
            "Claude continued",
        ),
    ] {
        app.gone("esc to interrupt");
        app.send("/attach");
        app.see(&format!("cloud:{agent}"));
        app.see(title);
        app.keys(&format!("{title}\r"));
        app.see(&format!("{agent} · cloud"));
        app.see(prior);
        replays.push((title, prior, app.text()));
        app.send("one more turn");
        app.see(reply);
    }
    app.gone("esc to interrupt");
    app.send("/exit");
    assert!(app.ended());
    app.assert_restored();
    crate::host::stop_host(app.dir.path());
    assert_eq!(relay.connections.load(Ordering::SeqCst), before);
    for (title, prior, replay) in replays {
        assert_eq!(replay.matches(prior).count(), 1, "{replay}");
        assert!(!replay.contains("Handoff notes"), "{replay}");
        assert!(replay.contains(&format!("❯ {title}")), "{replay}");
    }
}

/// Answers after a few seconds.
const SLOW: &str = r#"
import json, sys, time

def send(o):
    print(json.dumps(dict(o, jsonrpc="2.0")), flush=True)

for line in sys.stdin:
    m = json.loads(line)
    method, mid = m.get("method"), m.get("id")
    if method == "initialize":
        send({"id":mid,"result":{"protocolVersion":1,"agentCapabilities":{}}})
    elif method == "session/new":
        send({"id":mid,"result":{"sessionId":"s1"}})
    elif method == "session/prompt":
        time.sleep(4)
        send({"method":"session/update","params":{"sessionId":"s1","update":
            {"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"slow answer"}}}})
        send({"id":mid,"result":{"stopReason":"end_turn"}})
"#;

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_cut_connection_is_shown_until_it_is_back() {
    let agent = Agent {
        name: "claude",
        script: SLOW,
        acp: true,
    };
    let Some((_server, relay, dir)) = sandbox(&[agent]).await else {
        return;
    };
    let mut app = start(dir);
    app.see("claude · cloud");
    app.send("take your time");
    app.see("Working");
    relay.refuse(Duration::from_secs(2));
    relay.cut();
    app.see("Reconnecting to the server");
    app.see("slow answer");
    app.gone("Reconnecting");
    app.gone("esc to interrupt");
    relay.refuse(Duration::from_secs(2));
    relay.cut();
    app.see("The connection to the server was lost. Reconnecting");
    app.gone("Reconnecting");
    app.send("/exit");
    assert!(app.ended());
    app.assert_restored();
    crate::host::stop_host(app.dir.path());
}
