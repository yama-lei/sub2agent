//! The TUI's Host-backed cloud route. Only the vendor harness is a fixture.
//! Exercise the real Go server, WSS, stdio MCP, subprocess and Host IPC.
#![cfg(unix)]
#![allow(clippy::expect_used, clippy::unwrap_used)]

#[allow(dead_code)]
#[path = "native/relay.rs"]
mod relay;
#[allow(dead_code)]
#[path = "../../remote/tests/remote/server.rs"]
mod server;

use std::path::Path;
use std::process::{Child, Command, Stdio};
use std::sync::atomic::Ordering;
use std::time::{Duration, Instant};

use serde_json::{Value, json};
use sub_host::client::{ClientError, HostClient, Target};
use sub_host::host::{META_AGENT_ID, METHOD_BACKGROUND};
use sub_host::ipc;
use sub_host::paths::Paths;
use sub_wire::config::{self, ClientConfig, ShellPolicy};

const LIMIT: Duration = Duration::from_secs(25);

// "go" waits for the interactive client to leave. A read and two refused
// operations exercise the provider without any UI attached. A subsequent
// write requires its explicit approval after reattach.
const AGENT: &str = r#"
import json, os, subprocess, sys, time

def send(o):
    print(json.dumps(dict(o, jsonrpc="2.0")), flush=True)

def say(text):
    send({"method":"session/update","params":{"sessionId":sid,"update":
        {"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":text}}}})

def rpc(method, params):
    print(json.dumps({"jsonrpc":"2.0","id":1,"method":method,"params":params}),
          file=shim.stdin, flush=True)
    return json.loads(shim.stdout.readline())["result"]

def tool(name, **args):
    return rpc("tools/call", {"name":name,"arguments":args})

sid = "cloud-" + str(os.getpid())
for line in sys.stdin:
    m = json.loads(line)
    method, mid = m.get("method"), m.get("id")
    if method == "initialize":
        assert m["params"]["clientCapabilities"]["terminal"] == False
        send({"id":mid,"result":{"protocolVersion":1,"agentCapabilities":{}}})
    elif method == "session/new":
        run = [SERVER_BIN] + m["params"]["mcpServers"][0]["args"]
        send({"id":mid,"result":{"sessionId":sid}})
    elif method == "session/prompt":
        open(os.path.join(DIR,"count"),"a").write("1")
        text = m["params"]["prompt"][0]["text"]
        if text == "hang":
            continue
        deadline = time.monotonic() + 60
        while not os.path.exists(os.path.join(DIR,"go")):
            assert time.monotonic() < deadline
            time.sleep(0.02)
        shim = subprocess.Popen(run, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        rpc("initialize", {})
        read = tool("Read", file_path="input.txt")
        outside = tool("Write", file_path="../outside.txt", content="refuse")
        shell = tool("Bash", command="echo refuse")
        assert outside.get("isError") and shell.get("isError"), (outside, shell)
        say("read locally " + read["content"][0]["text"])
        send({"id":"ask","method":"session/request_permission","params":{
            "sessionId":sid,"toolCall":{"toolCallId":"write","title":"Write output"},
            "options":[{"optionId":"yes","kind":"allow_once","name":"Yes"},
                       {"optionId":"no","kind":"reject_once","name":"No"}]}})
        answer = json.loads(sys.stdin.readline())
        if answer.get("result",{}).get("outcome",{}).get("optionId") == "yes":
            output = "output.txt"
            if text in ("left", "right"):
                output = text + ".txt"
                open(os.path.join(DIR,text), "w").close()
                for side in ("left", "right"):
                    while not os.path.exists(os.path.join(DIR,side)):
                        assert time.monotonic() < deadline
                        time.sleep(0.02)
            written = tool("Write", file_path=output, content="approved")
            assert not written.get("isError"), written
            say("write done")
        else:
            say("write refused")
        shim.stdin.close()
        shim.wait()
        send({"id":mid,"result":{"stopReason":"end_turn"}})
"#;

struct Host {
    child: Child,
    target: Target,
}

impl Drop for Host {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

impl Host {
    fn start(server: &server::Server, cfg: &ClientConfig, ca: &str) -> Self {
        let config = server.path("client/config.toml");
        config::write_client(&config, cfg).unwrap();
        let run = server.path("run");
        let paths = Paths::in_run_dir(&config, run.join("sub2agent")).unwrap();
        std::fs::write(server.path("ca.pem"), ca).unwrap();
        std::fs::create_dir_all(server.path("home")).unwrap();
        let child = Command::new(env!("CARGO_BIN_EXE_sub-next"))
            .args(["host", "--config"])
            .arg(&config)
            .env("HOME", server.path("home"))
            .env("XDG_RUNTIME_DIR", &run)
            .env("SSL_CERT_FILE", server.path("ca.pem"))
            .env("NO_PROXY", "*")
            .env_remove("SUB2AGENT_CONFIG")
            .env_remove("SUB2AGENT_SERVER")
            .env_remove("SUB2AGENT_TOKEN")
            .stdout(Stdio::null())
            .spawn()
            .unwrap();
        let host = Self {
            child,
            target: Target::Local {
                paths: paths.clone(),
                config,
                exe: None,
            },
        };
        wait(|| ipc::ping(&paths, Duration::from_secs(1)).is_ok());
        host
    }

    fn connect(&self, agent: &str) -> HostClient {
        HostClient::open(&self.target, agent).unwrap()
    }

    fn stop(mut self) {
        let Target::Local { paths, .. } = &self.target else {
            unreachable!()
        };
        // Every test has already closed its sessions. Retrying a failed
        // acknowledgement just dials a Host that may already have exited.
        ipc::stop(paths).expect("the exiting Host must acknowledge stop");
        wait(|| self.child.try_wait().unwrap().is_some_and(|s| s.success()));
    }
}

#[track_caller]
fn wait(mut done: impl FnMut() -> bool) {
    let deadline = Instant::now() + LIMIT;
    while !done() {
        assert!(Instant::now() < deadline, "timed out");
        std::thread::sleep(Duration::from_millis(20));
    }
}

fn refused(result: Result<Value, ClientError>) {
    assert!(
        matches!(result, Err(ClientError::Rpc { code: -32002, .. })),
        "{result:?}"
    );
}

fn cannot_see(host: &Host, agent: &str, cwd: &Path, sid: &str) {
    let mut other = host.connect(agent);
    assert!(other.list(Some(cwd)).unwrap().is_empty());
    refused(other.status(sid));
    refused(other.attach(sid, cwd));
    refused(other.call(
        "_com.subagent/session/attach",
        json!({"sessionId":sid,"generation":"old"}),
    ));
}

fn server() -> Option<server::Server> {
    let agent = server::Agent {
        name: "claude",
        script: AGENT,
        acp: true,
    };
    server::Server::start_keepalive(&[agent], "8m", "2s")
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn cloud_worker_survives_ui_exit_and_retains_local_gate_and_approval() {
    let Some(server) = server() else { return };
    let (relay, ca) = relay::Relay::start_tls(&server.address).await;
    let mut cfg = server.config();
    cfg.server = format!(
        "wss://localhost:{}",
        relay.address.split(':').nth(1).unwrap()
    );
    cfg.policy.shell = ShellPolicy::Deny;
    let cwd = server.path("project");
    std::fs::create_dir_all(&cwd).unwrap();
    std::fs::write(cwd.join("input.txt"), "visible").unwrap();
    let host = Host::start(&server, &cfg, &ca);
    let mut ui = host.connect("cloud:claude");
    let sid = ui.new_session(&cwd, None).unwrap();
    ui.prompt(&sid, "work").unwrap();
    wait(|| server.path("count").exists());
    let st = ui.status(&sid).unwrap();
    let ack = ui
        .call(
            METHOD_BACKGROUND,
            json!({
                "sessionId": sid,
                "generation": st["generation"],
                "taskId": st["activeTaskId"],
                "operationId": "background-test"
            }),
        )
        .unwrap();
    assert_eq!(ack["disposition"], "background");
    drop(ui);

    // The Host's ordinary reconnect grace expires without any open UI.
    std::thread::sleep(Duration::from_secs(16));
    std::fs::write(server.path("go"), "").unwrap();
    let mut all = host.connect("");
    let sessions = all.list(Some(&cwd)).unwrap();
    assert_eq!(sessions.len(), 1);
    assert_eq!(sessions[0]["sessionId"], sid);
    assert_eq!(sessions[0]["_meta"][META_AGENT_ID], "cloud:claude");
    wait(|| all.status(&sid).unwrap()["activity"] == "waiting");
    assert_eq!(all.status(&sid).unwrap()["attachments"], 0);
    assert!(!cwd.join("output.txt").exists());
    assert!(!server.path("outside.txt").exists());
    assert!(
        !std::fs::read_to_string(server.path("client/host/sessions.json"))
            .unwrap()
            .contains(&server.key)
    );

    // A different agent, key or endpoint never inherits the journal or ask.
    cannot_see(&host, "cloud:codex", &cwd, &sid);
    cannot_see(&host, "local:claude", &cwd, &sid);
    let config = server.path("client/config.toml");
    let mut other = cfg.clone();
    other.token = sub_wire::Secret::new("sub_k_different");
    config::write_client(&config, &other).unwrap();
    cannot_see(&host, "", &cwd, &sid);
    // Even a picker that remained open while the sign-in changed cannot
    // start reading a previous identity's history.
    assert!(all.list(Some(&cwd)).unwrap().is_empty());
    refused(all.attach(&sid, &cwd));
    other = cfg.clone();
    other.server = "wss://example.invalid".into();
    config::write_client(&config, &other).unwrap();
    cannot_see(&host, "cloud:claude", &cwd, &sid);
    config::write_client(&config, &cfg).unwrap();

    let mut back = host.connect("cloud:claude");
    back.attach(&sid, &cwd).unwrap();
    let mut replay = String::new();
    loop {
        let msg = back.next(LIMIT).unwrap();
        if msg["method"] == "session/request_permission" {
            assert_eq!(msg["params"]["sessionId"], sid);
            assert!(replay.contains("visible"), "{replay}");
            back.answer(
                &msg["id"],
                json!({"outcome":{"outcome":"selected","optionId":"yes"}}),
            )
            .unwrap();
            break;
        }
        replay += &msg.to_string();
    }
    wait(|| back.status(&sid).unwrap()["lastOutcome"] == "end_turn");
    assert_eq!(
        std::fs::read_to_string(cwd.join("output.txt")).unwrap(),
        "approved"
    );
    assert_eq!(std::fs::read_to_string(server.path("count")).unwrap(), "1");
    assert_eq!(relay.connections.load(Ordering::SeqCst), 1);
    back.leave(&sid).unwrap();
    host.stop();
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn cloud_worker_disconnect_reports_uncertain_outcome_without_replaying() {
    let Some(server) = server() else { return };
    let (relay, ca) = relay::Relay::start_tls(&server.address).await;
    let mut cfg = server.config();
    cfg.server = format!(
        "wss://localhost:{}",
        relay.address.split(':').nth(1).unwrap()
    );
    let cwd = server.path("project");
    std::fs::create_dir_all(&cwd).unwrap();
    let host = Host::start(&server, &cfg, &ca);
    let mut ui = host.connect("cloud:claude");
    let sid = ui.new_session(&cwd, None).unwrap();
    ui.prompt(&sid, "hang").unwrap();
    wait(|| server.path("count").exists());
    relay.cut();
    loop {
        let msg = ui.next(LIMIT).unwrap();
        if msg["error"].is_object() {
            assert!(
                msg["error"]["message"]
                    .as_str()
                    .unwrap()
                    .contains("unknown"),
                "{msg}"
            );
            break;
        }
    }
    wait(|| ui.status(&sid).unwrap()["runtime"] == "unloaded");
    assert_eq!(std::fs::read_to_string(server.path("count")).unwrap(), "1");
    assert_eq!(relay.connections.load(Ordering::SeqCst), 1);
    host.stop();
}

#[test]
fn init_does_not_keep_old_secrets_or_save_an_unverified_identity() {
    let Some(server) = server() else { return };
    let config = server.path("client/config.toml");
    let mut cfg = server.config();
    cfg.transcript.key = sub_wire::Secret::new("sensitive-old-key");
    config::write_client(&config, &cfg).unwrap();
    let init = |args: &[&str], token: &str| {
        Command::new(env!("CARGO_BIN_EXE_sub-next"))
            .args(["init", "--config"])
            .arg(&config)
            .args(args)
            .env("SUB2AGENT_TOKEN", token)
            .env_remove("SUB2AGENT_SERVER")
            .output()
            .unwrap()
    };
    let original = std::fs::read(&config).unwrap();
    let invalid = init(&[], "sub_k_invalid");
    assert!(!invalid.status.success(), "accepted invalid API key");
    assert_eq!(original, std::fs::read(&config).unwrap());
    assert!(!String::from_utf8_lossy(&invalid.stderr).contains("sub_k_invalid"));
    assert!(
        init(&["--server", "https://example.invalid"], "")
            .status
            .success()
    );
    let changed = config::read_client_file(&config).unwrap();
    assert!(changed.token.is_empty());
    assert!(changed.transcript.key.is_empty());
    let valid = init(&["--server", &cfg.server], &server.key);
    assert!(valid.status.success(), "{valid:?}");
    let saved = config::read_client_file(&config).unwrap();
    assert_eq!(saved.token, cfg.token);
    assert!(saved.transcript.key.is_empty());
    assert!(!String::from_utf8_lossy(&valid.stderr).contains(&server.key));
    assert!(!String::from_utf8_lossy(&valid.stdout).contains(&server.key));
}

#[test]
fn login_never_saves_a_transcript_key_under_another_configured_identity() {
    let Some(server) = server() else { return };
    let config = server.path("client/config.toml");
    let mut cfg = server.config();
    cfg.server = "https://example.invalid".into();
    cfg.token = sub_wire::Secret::new("sub_k_other");
    config::write_client(&config, &cfg).unwrap();
    let mut login = Command::new(env!("CARGO_BIN_EXE_sub-next"))
        .args(["login", "--config"])
        .arg(&config)
        .env("SUB2AGENT_SERVER", &server.url)
        .env("SUB2AGENT_TOKEN", &server.key)
        .stdin(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();
    use std::io::Write;
    let _ = writeln!(login.stdin.take().unwrap(), "{}", server.password);
    let result = login.wait_with_output().unwrap();
    assert!(!result.status.success(), "stored another identity's key");
    let error = String::from_utf8_lossy(&result.stderr);
    assert!(error.contains("override"), "{error}");
    assert_eq!(config::read_client_file(&config).unwrap(), cfg);
}

/// Exercise the real sandbox too. Unlike the other harnesses this one can
/// communicate only over stdio and the sandbox's MCP bridge. It has no
/// access to the test directory, database or the client's project.
#[cfg(target_os = "linux")]
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn sandboxed_cloud_worker_reads_through_stdio_mcp_and_wss() {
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
        eprintln!("bwrap unavailable, skipping sandboxed MCP exercise");
        return;
    }
    let script = r#"
import json, os, subprocess, sys
def send(o):
    print(json.dumps(dict(o, jsonrpc="2.0")), flush=True)
for line in sys.stdin:
    m = json.loads(line)
    method, mid = m.get("method"), m.get("id")
    if method == "initialize":
        assert not os.path.exists(os.path.join(DIR,"db.sqlite"))
        assert not os.path.exists(os.path.join(DIR,"project/input.txt"))
        assert "SUB2AGENT_TOKEN" not in os.environ
        send({"id":mid,"result":{"protocolVersion":1,"agentCapabilities":{}}})
    elif method == "session/new":
        shim = m["params"]["mcpServers"][0]
        run = [shim["command"]] + shim["args"]
        send({"id":mid,"result":{"sessionId":"isolated"}})
    elif method == "session/prompt":
        proc = subprocess.Popen(run, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        def rpc(i, method, params):
            print(json.dumps({"jsonrpc":"2.0","id":i,"method":method,"params":params}),
                  file=proc.stdin, flush=True)
            return json.loads(proc.stdout.readline())["result"]
        rpc(1, "initialize", {})
        read = rpc(2, "tools/call", {"name":"Read","arguments":{"file_path":"input.txt"}})
        proc.stdin.close()
        proc.wait()
        send({"method":"session/update","params":{"sessionId":"isolated","update":
            {"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":read["content"][0]["text"]}}}})
        send({"id":mid,"result":{"stopReason":"end_turn"}})
"#;
    let agent = server::Agent {
        name: "claude",
        script,
        acp: true,
    };
    let Some(server) = server::Server::start_with_engine(&[agent], "8m", "2s", "bwrap") else {
        return;
    };
    let (relay, ca) = relay::Relay::start_tls(&server.address).await;
    let mut cfg = server.config();
    cfg.server = format!(
        "wss://localhost:{}",
        relay.address.split(':').nth(1).unwrap()
    );
    let cwd = server.path("project");
    std::fs::create_dir_all(&cwd).unwrap();
    std::fs::write(cwd.join("input.txt"), "only-on-client").unwrap();
    let host = Host::start(&server, &cfg, &ca);
    let mut ui = host.connect("cloud:claude");
    let sid = ui.new_session(&cwd, None).unwrap();
    ui.prompt(&sid, "read").unwrap();
    let mut output = String::new();
    loop {
        let msg = ui.next(LIMIT).unwrap();
        if msg["result"]["stopReason"] == "end_turn" {
            break;
        }
        assert!(!msg["error"].is_object(), "{msg}");
        output += &msg.to_string();
    }
    assert!(output.contains("only-on-client"), "{output}");
    ui.leave(&sid).unwrap();
    host.stop();
}

/// One directory, two independent sessions. Neither task may proceed on
/// the other's approval. The harness waits for both grants before either
/// write, so a workspace-wide writer lock would stall the test.
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn independent_cloud_sessions_write_in_the_same_directory() {
    let Some(server) = server() else { return };
    let (relay, ca) = relay::Relay::start_tls(&server.address).await;
    let mut cfg = server.config();
    cfg.server = format!(
        "wss://localhost:{}",
        relay.address.split(':').nth(1).unwrap()
    );
    cfg.policy.shell = ShellPolicy::Deny;
    let cwd = server.path("project");
    std::fs::create_dir_all(&cwd).unwrap();
    std::fs::write(cwd.join("input.txt"), "shared").unwrap();
    std::fs::write(server.path("go"), "").unwrap();
    let host = Host::start(&server, &cfg, &ca);
    let start = |which: &str| {
        let mut ui = host.connect("cloud:claude");
        let id = ui.new_session(&cwd, None).unwrap();
        ui.prompt(&id, which).unwrap();
        (ui, id)
    };
    let (mut left, a) = start("left");
    let (mut right, b) = start("right");
    assert_ne!(a, b);
    wait(|| {
        left.status(&a).unwrap()["activity"] == "waiting"
            && right.status(&b).unwrap()["activity"] == "waiting"
    });
    let approve = |ui: &mut HostClient, id: &str| {
        loop {
            let msg = ui.next(LIMIT).unwrap();
            if msg["method"] == "session/request_permission" {
                assert_eq!(msg["params"]["sessionId"], id);
                ui.answer(
                    &msg["id"],
                    json!({"outcome":{"outcome":"selected","optionId":"yes"}}),
                )
                .unwrap();
                break;
            }
        }
    };
    approve(&mut left, &a);
    wait(|| server.path("left").exists());
    assert_eq!(right.status(&b).unwrap()["activity"], "waiting");
    assert!(!server.path("right").exists());
    approve(&mut right, &b);
    wait(|| {
        left.status(&a).unwrap()["lastOutcome"] == "end_turn"
            && right.status(&b).unwrap()["lastOutcome"] == "end_turn"
    });
    for file in ["left.txt", "right.txt"] {
        assert_eq!(std::fs::read_to_string(cwd.join(file)).unwrap(), "approved");
    }
    assert_eq!(relay.connections.load(Ordering::SeqCst), 2);
    left.leave(&a).unwrap();
    right.leave(&b).unwrap();
    host.stop();
}

/// A loopback /v1/me reply. A config edit made while the request is
/// outstanding must survive the client's update.
fn init_verification(body: &'static str, concurrent_edit: bool) -> (bool, ClientConfig) {
    use std::io::{BufRead, BufReader, Write};
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("config.toml");
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let cfg = ClientConfig {
        server: format!("http://{}", listener.local_addr().unwrap()),
        ..ClientConfig::default()
    };
    config::write_client(&path, &cfg).unwrap();
    let file = path.clone();
    let server = std::thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        stream.set_read_timeout(Some(LIMIT)).unwrap();
        let mut reader = BufReader::new(&stream);
        let mut line = String::new();
        while reader.read_line(&mut line).unwrap() > 0 {
            if line.trim().is_empty() {
                break;
            }
            line.clear();
        }
        if concurrent_edit {
            config::update_client(&file, |c| c.policy.shell = ShellPolicy::Deny).unwrap();
        }
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
            body.len()
        )
        .unwrap();
    });
    let result = Command::new(env!("CARGO_BIN_EXE_sub-next"))
        .args(["init", "--config"])
        .arg(&path)
        .env("SUB2AGENT_TOKEN", "sub_k_test")
        .env_remove("SUB2AGENT_SERVER")
        .output()
        .unwrap();
    server.join().unwrap();
    (
        result.status.success(),
        config::read_client_file(&path).unwrap(),
    )
}

#[test]
fn init_refuses_an_anonymous_success_response() {
    let (success, saved) = init_verification("{}", false);
    assert!(!success);
    assert!(saved.token.is_empty());
}

#[test]
fn init_preserves_policy_edits_during_verification() {
    let (success, saved) = init_verification(r#"{"user":"tester"}"#, true);
    assert!(success);
    assert_eq!(saved.policy.shell, ShellPolicy::Deny);
}
