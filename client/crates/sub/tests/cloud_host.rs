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
open(os.path.join(DIR,"pids"),"a").write(str(os.getpid()) + "\n")
hanging = None
for line in sys.stdin:
    m = json.loads(line)
    method, mid = m.get("method"), m.get("id")
    if method == "initialize":
        assert m["params"]["clientCapabilities"]["terminal"] == False
        send({"id":mid,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":True}}})
    elif method == "session/new":
        run = [SERVER_BIN] + m["params"]["mcpServers"][0]["args"]
        send({"id":mid,"result":{"sessionId":sid}})
    elif method == "session/load":
        sid = m["params"]["sessionId"]
        run = [SERVER_BIN] + m["params"]["mcpServers"][0]["args"]
        say("old history")
        send({"id":mid,"result":{}})
    elif method == "session/cancel" and hanging:
        say("wound down")
        send({"id":hanging,"result":{"stopReason":"cancelled"}})
        hanging = None
    elif method == "session/prompt":
        open(os.path.join(DIR,"count"),"a").write("1")
        blocks = m["params"]["prompt"]
        text = blocks[-1]["text"]
        if text == "hang":
            hanging = mid
            send({"method":"session/update","params":{"sessionId":sid,"update":
                {"sessionUpdate":"tool_call","toolCallId":"b","title":"Build it","status":"in_progress"}}})
            continue
        if text.startswith("say"):
            say("heard " + " ".join(b["text"] for b in blocks))
            send({"id":mid,"result":{"stopReason":"end_turn"}})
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
    server_with("")
}

fn server_with(extra: &str) -> Option<server::Server> {
    let agent = server::Agent {
        name: "claude",
        script: AGENT,
        acp: true,
    };
    server::Server::start_config(&[agent], "8m", "2s", "none", extra)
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

/// A server behind a relay that can be cut, a Host and an open session.
struct Cloud {
    server: server::Server,
    relay: relay::Relay,
    host: Host,
    ui: HostClient,
    sid: String,
}

impl Cloud {
    async fn open() -> Option<Self> {
        Self::open_with("").await
    }

    /// The turn is cancelled after a second without a connection.
    async fn impatient() -> Option<Self> {
        Self::open_with("offline_cancel = \"1s\"").await
    }

    async fn open_with(extra: &str) -> Option<Self> {
        Self::with(server_with(extra)?).await
    }

    async fn with(server: server::Server) -> Option<Self> {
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
        std::fs::write(server.path("go"), "").unwrap();
        let host = Host::start(&server, &cfg, &ca);
        let mut ui = host.connect("cloud:claude");
        let sid = ui.new_session(&cwd, None).unwrap();
        Some(Self {
            server,
            relay,
            host,
            ui,
            sid,
        })
    }

    fn prompts(&self) -> usize {
        std::fs::read_to_string(self.server.path("count"))
            .unwrap_or_default()
            .len()
    }

    fn runtime(&mut self, want: &str) {
        let (ui, sid) = (&mut self.ui, &self.sid);
        wait(|| ui.status(sid).unwrap()["runtime"] == want);
    }

    /// What arrives up to the answer of the running prompt.
    fn answer(&mut self) -> (String, Value) {
        let mut seen = String::new();
        loop {
            let msg = self.ui.next(LIMIT).unwrap();
            if msg["method"].is_null() {
                return (seen, msg);
            }
            seen += &msg.to_string();
        }
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_short_cut_is_shown_and_changes_nothing_else() {
    let Some(mut c) = Cloud::open().await else {
        return;
    };
    std::fs::remove_file(c.server.path("go")).unwrap();
    c.ui.prompt(&c.sid, "work").unwrap();
    wait(|| c.prompts() == 1);
    c.relay.refuse(Duration::from_secs(2));
    c.relay.cut();
    let (ui, sid) = (&mut c.ui, &c.sid);
    wait(|| ui.status(sid).unwrap()["connection"] == "reconnecting");
    let status = ui.status(sid).unwrap();
    assert_eq!(
        (&status["runtime"], &status["activity"]),
        (&json!("live"), &json!("running"))
    );
    std::fs::write(c.server.path("go"), "").unwrap();
    let mut seen = String::new();
    let ask = loop {
        let msg = c.ui.next(LIMIT).unwrap();
        if msg["method"] == "session/request_permission" {
            break msg["id"].clone();
        }
        seen += &msg.to_string();
    };
    assert!(
        seen.contains("read locally") && seen.contains("visible"),
        "{seen}"
    );
    assert!(c.ui.status(&c.sid).unwrap()["connection"].is_null());
    // The approval outlives a second cut.
    c.relay.cut();
    let yes = json!({"outcome":{"outcome":"selected","optionId":"yes"}});
    c.ui.answer(&ask, yes).unwrap();
    assert_eq!(c.answer().1["result"]["stopReason"], "end_turn");
    let written = std::fs::read_to_string(c.server.path("project/output.txt")).unwrap();
    assert_eq!((written.as_str(), c.prompts()), ("approved", 1));
    c.ui.leave(&c.sid).unwrap();
    c.host.stop();
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_long_cut_interrupts_the_turn_and_the_next_message_resumes_it() {
    let Some(mut c) = Cloud::impatient().await else {
        return;
    };
    c.ui.prompt(&c.sid, "hang").unwrap();
    wait(|| c.prompts() == 1);
    let mut seen = String::new();
    while !seen.contains("Build it") {
        seen += &c.ui.next(LIMIT).unwrap().to_string();
    }
    c.relay.refuse(Duration::from_secs(3));
    c.relay.cut();
    let (_, end) = c.answer();
    let error = end["error"]["message"].as_str().unwrap();
    assert_eq!(end["error"]["data"]["reason"], "interrupted", "{end}");
    assert!(error.contains("connection to the server was lost"), "{end}");
    assert!(error.contains("run in part: Build it"), "{end}");
    // Nothing runs by itself.
    std::thread::sleep(Duration::from_millis(2500));
    assert_eq!(c.prompts(), 1);

    c.ui.prompt(&c.sid, "say go on").unwrap();
    let (seen, end) = c.answer();
    // What the agent still wrote comes first.
    assert!(seen.contains("wound down"), "{seen}");
    assert_eq!(end["result"]["stopReason"], "end_turn", "{end}");
    assert!(seen.contains("heard Note from sub2agent"), "{seen}");
    assert!(
        seen.contains("say go on") && !seen.contains("old history"),
        "{seen}"
    );
    assert_eq!(c.prompts(), 2);
    c.runtime("live");
    c.ui.leave(&c.sid).unwrap();
    c.host.stop();
}

/// The worker is gone, so nothing can go back to its agent, which still runs
/// on the server. The next message ends that one and resumes in a new one.
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_new_worker_replaces_the_agent_the_old_one_left_running() {
    let Some(mut c) = Cloud::open().await else {
        return;
    };
    c.ui.prompt(&c.sid, "hang").unwrap();
    wait(|| c.prompts() == 1);
    let host = c.host.child.id().to_string();
    let worker = Command::new("pgrep").args(["-P", &host]).output().unwrap();
    let worker = String::from_utf8(worker.stdout).unwrap();
    let kill = Command::new("kill")
        .args(["-KILL", worker.trim()])
        .status()
        .unwrap();
    assert!(kill.success(), "one worker, not {worker:?}");
    let (_, end) = c.answer();
    assert_eq!(end["error"]["data"]["reason"], "interrupted", "{end}");
    let agents = || std::fs::read_to_string(c.server.path("pids")).unwrap();
    let first = format!("/proc/{}", agents().trim());
    std::thread::sleep(Duration::from_millis(500));
    assert!(Path::new(&first).exists(), "the server ended it by itself");

    c.ui.prompt(&c.sid, "say go on").unwrap();
    let (seen, end) = c.answer();
    assert_eq!(end["result"]["stopReason"], "end_turn", "{end}");
    assert!(seen.contains("say go on"), "{seen}");
    let agents = std::fs::read_to_string(c.server.path("pids")).unwrap();
    assert_eq!((agents.lines().count(), c.prompts()), (2, 2));
    assert!(
        !Path::new(&first).exists(),
        "two agents in one conversation"
    );
    c.ui.leave(&c.sid).unwrap();
    c.host.stop();
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn an_approval_is_void_after_a_long_cut() {
    let Some(mut c) = Cloud::impatient().await else {
        return;
    };
    c.ui.prompt(&c.sid, "work").unwrap();
    let ask = loop {
        let msg = c.ui.next(LIMIT).unwrap();
        if msg["method"] == "session/request_permission" {
            break msg["id"].clone();
        }
    };
    c.relay.refuse(Duration::from_secs(3));
    c.relay.cut();
    assert_eq!(c.answer().1["error"]["data"]["reason"], "interrupted");
    // The late answer approves nothing, now or after the conversation is
    // back.
    let yes = json!({"outcome":{"outcome":"selected","optionId":"yes"}});
    c.ui.answer(&ask, yes).unwrap();
    c.ui.prompt(&c.sid, "say go on").unwrap();
    assert_eq!(c.answer().1["result"]["stopReason"], "end_turn");
    assert!(!c.server.path("project/output.txt").exists());
    assert_eq!(c.prompts(), 2);
    c.ui.leave(&c.sid).unwrap();
    c.host.stop();
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_message_the_server_refuses_comes_back_with_the_reason() {
    let Some(mut c) = Cloud::open().await else {
        return;
    };
    c.ui.prompt(&c.sid, "say first").unwrap();
    assert!(c.answer().1["result"].is_object());
    c.server.account("disable", "claude-1");
    c.server.restart();
    c.runtime("interrupted");
    c.ui.prompt(&c.sid, "say later").unwrap();
    let (_, end) = c.answer();
    assert_eq!(end["error"]["data"]["unsent"], true, "{end}");
    let error = end["error"]["message"].as_str().unwrap();
    assert!(error.contains("no claude account is free"), "{end}");
    c.runtime("interrupted");
    c.server.account("enable", "claude-1");
    c.ui.prompt(&c.sid, "say later").unwrap();
    assert_eq!(c.answer().1["result"]["stopReason"], "end_turn");
    assert_eq!(c.prompts(), 2);
    c.ui.leave(&c.sid).unwrap();
    c.host.stop();
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_message_sent_while_offline_waits_for_the_server() {
    let Some(mut c) = Cloud::open().await else {
        return;
    };
    c.ui.prompt(&c.sid, "say first").unwrap();
    assert!(c.answer().1["result"].is_object());
    c.relay.refuse(Duration::from_secs(4));
    c.relay.cut();
    let (ui, sid) = (&mut c.ui, &c.sid);
    wait(|| ui.status(sid).unwrap()["connection"] == "reconnecting");
    c.ui.prompt(&c.sid, "say later").unwrap();
    std::thread::sleep(Duration::from_millis(500));
    assert_eq!(c.prompts(), 1);
    assert_eq!(c.ui.status(&c.sid).unwrap()["runtime"], "live");
    let (seen, end) = c.answer();
    assert_eq!(end["result"]["stopReason"], "end_turn", "{end}");
    // No turn was interrupted, so there is nothing to explain.
    assert!(seen.contains("heard say later"), "{seen}");
    assert_eq!(c.prompts(), 2);
    c.ui.leave(&c.sid).unwrap();
    c.host.stop();
}

/// An agent that, like claude, keeps a conversation in a file of its own
/// home and can load only what it finds there.
fn agent_with_transcripts() -> String {
    let file = r#"
def transcript():
    root = os.path.join(os.environ["HOME"], ".claude", "projects",
                        "".join(c if c.isascii() and c.isalnum() else "-" for c in os.getcwd()))
    os.makedirs(root, exist_ok=True)
    return os.path.join(root, sid + ".jsonl")

sid = "cloud-"#;
    let script = AGENT
        .replacen("\nsid = \"cloud-", file, 1)
        .replacen(
            "        say(\"old history\")\n",
            "        if not os.path.exists(transcript()):\n            \
             send({\"id\":mid,\"error\":{\"code\":-32002,\"message\":\"Resource not found\"}})\n            \
             continue\n        say(\"old history\")\n",
            1,
        )
        .replacen(
            "        text = blocks[-1][\"text\"]\n",
            "        text = blocks[-1][\"text\"]\n        \
             open(transcript(),\"a\").write(json.dumps({\"cwd\":os.getcwd(),\"text\":text}) + \"\\n\")\n",
            1,
        );
    assert_eq!(script.matches("transcript()").count(), 3, "{script}");
    script
}

/// A redeployed server lost a conversation for good: its transcript was on
/// this computer, but the Host never said which one it was about to load,
/// so the server did not ask for it ("Resource not found").
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_conversation_comes_back_from_the_local_transcript() {
    let script = agent_with_transcripts();
    let agent = server::Agent {
        name: "claude",
        script: &script,
        acp: true,
    };
    let Some(server) = server::Server::start_config(&[agent], "8m", "2s", "none", "") else {
        return;
    };
    // No cloud sync: nothing is archived.
    let Some(mut c) = Cloud::with(server).await else {
        return;
    };
    c.ui.prompt(&c.sid, "say first").unwrap();
    assert!(c.answer().1["result"].is_object());
    let projects = c.server.path("home/.claude/projects");
    let local = || {
        let folder = std::fs::read_dir(&projects).ok()?.next()?.ok()?.path();
        let file = std::fs::read_dir(folder).ok()?.next()?.ok()?.path();
        let text = std::fs::read_to_string(&file).ok()?;
        Some((file, text))
    };
    let lines = |n: usize| wait(|| local().is_some_and(|(_, t)| t.lines().count() == n));
    lines(1);

    // The Host brings it back itself.
    c.server.restart();
    c.runtime("interrupted");
    c.ui.prompt(&c.sid, "say second").unwrap();
    let (_, end) = c.answer();
    assert_eq!(end["result"]["stopReason"], "end_turn", "{end}");
    lines(2);

    // The user opens it again later, as `sub --resume` does.
    c.ui.leave(&c.sid).unwrap();
    c.server.restart();
    let cwd = c.server.path("project");
    let mut ui = c.host.connect("cloud:claude");
    ui.attach(&c.sid, &cwd).unwrap();
    ui.leave(&c.sid).unwrap();

    // Without the file the reason says what is missing.
    std::fs::remove_file(local().unwrap().0).unwrap();
    let mut ui = c.host.connect("cloud:claude");
    let error = ui.attach(&c.sid, &cwd).unwrap_err().to_string();
    assert!(error.contains("neither on this computer"), "{error}");
    c.host.stop();
}

#[test]
fn init_does_not_keep_the_old_sync_or_save_an_unverified_identity() {
    let Some(server) = server() else { return };
    let config = server.path("client/config.toml");
    let mut cfg = server.config();
    cfg.transcript.sync = true;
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
    assert!(!changed.transcript.sync);
    let valid = init(&["--server", &cfg.server], &server.key);
    assert!(valid.status.success(), "{valid:?}");
    let saved = config::read_client_file(&config).unwrap();
    assert_eq!(saved.token, cfg.token);
    assert!(!saved.transcript.sync);
    assert!(!String::from_utf8_lossy(&valid.stderr).contains(&server.key));
    assert!(!String::from_utf8_lossy(&valid.stdout).contains(&server.key));
}

/// The variables win over the saved sign-in: `sub login` still saves what
/// was pasted, and says why the next command will not use it.
#[test]
fn login_says_when_the_environment_overrides_it() {
    use std::io::Write;
    let Some(server) = server() else { return };
    let config = server.path("client/config.toml");
    let pasted = sub_wire::login::Login {
        server: server.url.clone(),
        key: sub_wire::Secret::new(server.key.clone()),
    };
    // As an ACP client's terminal sign-in runs it, and as a person does.
    for command in [&["acp", "claude", "--login"][..], &["login"]] {
        let _ = std::fs::remove_file(&config);
        let mut login = Command::new(env!("CARGO_BIN_EXE_sub-next"))
            .args(command)
            .arg("--config")
            .arg(&config)
            .env("SUB2AGENT_SERVER", "https://example.invalid")
            .env_remove("SUB2AGENT_TOKEN")
            .stdin(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()
            .unwrap();
        let text = pasted.to_text().unwrap();
        writeln!(login.stdin.take().unwrap(), "{}", text.expose()).unwrap();
        let result = login.wait_with_output().unwrap();
        let said = String::from_utf8_lossy(&result.stderr);
        assert!(result.status.success(), "{said}");
        assert!(said.contains("SUB2AGENT_SERVER is set here"), "{said}");
        assert!(!said.contains(&server.key), "{said}");
        let saved = config::read_client_file(&config).unwrap();
        assert_eq!(
            (saved.server, saved.token),
            (server.url.clone(), pasted.key.clone())
        );
    }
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

/// Only a conversation nobody else uses gives its account away, and it
/// comes back with its history.
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn an_account_is_taken_only_from_a_conversation_that_is_left() {
    let agent = server::Agent {
        name: "claude",
        script: AGENT,
        acp: true,
    };
    let Some(server) = server::Server::start_slots(&[agent], "8m", "2s", "none", "", 1) else {
        return;
    };
    let Some(mut c) = Cloud::with(server).await else {
        return;
    };
    let cwd = c.server.path("project");
    c.ui.prompt(&c.sid, "say first").unwrap();
    assert!(c.answer().1["result"].is_object());

    // Another terminal has it open as well: the new one has to wait.
    let mut second = c.host.connect("cloud:claude");
    second.attach(&c.sid, &cwd).unwrap();
    let mut next = c.host.connect("cloud:claude");
    let params =
        json!({ "cwd": cwd, "mcpServers": [], "_meta": { "com.subagent/leaving": c.sid } });
    let opening = std::thread::spawn(move || {
        let answer = next.call("session/new", params);
        (next, answer)
    });
    std::thread::sleep(Duration::from_secs(3));
    assert!(!opening.is_finished(), "it took an account in use");
    c.runtime("live");

    // That terminal leaves; now it may go.
    second.detach(&c.sid).unwrap();
    let (mut next, answer) = opening.join().unwrap();
    let other = answer.unwrap()["sessionId"].as_str().unwrap().to_string();
    c.runtime("interrupted");

    // Nobody has the new one open any more, so the first gets the account
    // back at once, with its history.
    next.detach(&other).unwrap();
    c.ui.prompt(&c.sid, "say second").unwrap();
    let (seen, end) = c.answer();
    assert_eq!(end["result"]["stopReason"], "end_turn", "{end}");
    assert!(seen.contains("heard say second"), "{seen}");
    c.ui.leave(&c.sid).unwrap();
    c.host.stop();
}
