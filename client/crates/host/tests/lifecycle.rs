//! Session lifecycle (spec §13.4, plan-v0.2 M2 acceptance): attach and
//! detach by generation, lost acknowledgements, background work that waits
//! for an answer, slow terminals and a Host that dies mid-turn. Each test is
//! named after the acceptance item it pins.

// clippy.toml allows these in test functions only, not in their helpers.
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod common;

use std::io::Write;
#[cfg(unix)]
use std::path::Path;
use std::process::{Child, Command, Stdio};
use std::time::{Duration, Instant};

use common::*;
use serde_json::{Value, json};
use sub_host::ipc;

/// `slow` takes a while, `ask` asks first, `big` writes a lot.
fn scenario() -> Value {
    let word = "x".repeat(16 << 10);
    let big: Vec<Value> = (0..128).map(|_| json!({ "text": word })).collect();
    json!({ "turns": [
        { "match": "slow", "steps": [{ "sleep_ms": 800 }, { "text": "ran:{{prompt}}" }] },
        { "match": "ask", "steps": [{ "sleep_ms": 300 }, { "permission": {
            "tool_call": { "toolCallId": "t1", "title": "Deploy", "kind": "execute" },
            "options": [
                { "optionId": "allow", "name": "Allow", "kind": "allow_once" },
                { "optionId": "deny", "name": "Deny", "kind": "reject_once" }
            ],
            "on": { "allow": [{ "text": "allowed" }], "deny": [{ "text": "denied" }], "cancelled": [{ "text": "aborted" }] }
        } }] },
        { "match": "big", "steps": big },
        { "match": "", "steps": [{ "text": "echo:{{prompt}}" }] }
    ] })
}

fn host_with(timers: sub_host::Timers) -> (Fixture, Running) {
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

fn reason(e: &Value) -> &str {
    e["data"]["reason"].as_str().unwrap_or_default()
}

#[test]
fn reconnect_grace_is_15_seconds_by_default() {
    assert_eq!(
        sub_host::Timers::default().reconnect,
        Duration::from_secs(15)
    );
}

#[test]
fn attach_joins_a_live_session_by_generation() {
    let (f, _r) = host_with(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    a.prompt(&id, "before");
    let generation = status(&mut a, &id)["generation"].clone();

    let mut b = terminal(&f);
    let stale = json!({ "sessionId": id, "generation": "g_old" });
    let e = b.err("_com.subagent/session/attach", stale);
    assert_eq!(
        (e["code"].as_i64(), reason(&e)),
        (Some(-32090), "staleGeneration")
    );
    let unknown = json!({ "sessionId": "s_nope", "generation": generation });
    assert_eq!(
        b.err("_com.subagent/session/attach", unknown)["code"],
        -32002
    );

    let joined = b.ok(
        "_com.subagent/session/attach",
        json!({ "sessionId": id, "generation": generation }),
    );
    assert_eq!(joined["attachments"], 2);
    assert_eq!(joined["runtime"], "live");
    b.wait_text("echo:before");
    // Attached for real: what one says, the other sees.
    a.prompt(&id, "after");
    b.wait_text("echo:after");
}

#[test]
fn detach_leaves_the_other_terminal_attached() {
    let (f, _r) = host_with(fast());
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    let mut b = terminal(&f);
    load(&mut b, &f, &id);
    let st = status(&mut a, &id);
    a.send_prompt(&id, "slow work");
    // Work runs, but b stays: a may go without a decision.
    let detach = json!({ "sessionId": id, "generation": st["generation"], "operationId": "d1" });
    let left = a.ok("_com.subagent/session/detach", detach.clone());
    assert_eq!(left["attachments"], 1);
    // A retry, after a lost answer, gets the same record.
    assert_eq!(a.ok("_com.subagent/session/detach", detach), left);
    b.wait_text("ran:slow work");
    let other =
        json!({ "sessionId": id, "generation": st["generation"], "operationId": "d1", "x": 1 });
    assert_eq!(
        reason(&a.err("_com.subagent/session/detach", other)),
        "conflict"
    );
}

#[test]
fn lost_background_acknowledgement_is_answered_from_the_record() {
    let mut timers = fast();
    timers.reconnect = Duration::from_millis(100);
    let (f, r) = host_with(timers);
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    a.send_prompt(&id, "slow job");
    let st = status(&mut a, &id);
    let grant = json!({
        "sessionId": id, "generation": st["generation"],
        "taskId": st["activeTaskId"], "operationId": "bg1"
    });
    // The answer is lost with the connection.
    a.call("_com.subagent/session/background", grant.clone());
    a.hang_up();
    let mut b = terminal(&f);
    wait_for("the grant", || status(&mut b, &id)["background"] == true);
    let again = b.ok("_com.subagent/session/background", grant);
    assert_eq!(again["disposition"], "background");
    assert_eq!(again["taskId"], st["activeTaskId"]);
    drop(b);
    wait_for("the job to finish", || r.host.busy_count() == 0);
    let mut c = terminal(&f);
    load(&mut c, &f, &id);
    assert_eq!(c.text().matches("ran:slow job").count(), 1);
}

#[test]
fn background_task_waits_for_a_terminal_to_answer() {
    let mut timers = fast();
    timers.reconnect = Duration::from_millis(100);
    timers.unload = Duration::from_millis(100);
    let (f, r) = host_with(timers);
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);
    a.send_prompt(&id, "ask");
    let st = status(&mut a, &id);
    let grant = json!({
        "sessionId": id, "generation": st["generation"],
        "taskId": st["activeTaskId"], "operationId": "bg1"
    });
    a.ok("_com.subagent/session/background", grant);
    a.hang_up();
    // Long after every grace, nobody approved it for want of an answer.
    std::thread::sleep(Duration::from_millis(800));
    assert_eq!(r.host.live_count(), 1);

    let mut b = terminal(&f);
    let seen = status(&mut b, &id);
    assert_eq!(seen["activity"], "waiting");
    assert_eq!(seen["background"], true);
    load(&mut b, &f, &id);
    let asked = b.take("reissued ask", |v| {
        is_request(v, "session/request_permission")
    });
    b.answer(
        &asked["id"],
        json!({ "outcome": { "outcome": "selected", "optionId": "allow" } }),
    );
    b.wait_text("allowed");
    wait_for("the grant to clear", || {
        let s = status(&mut b, &id);
        s["activity"] == "idle" && s["background"] == false
    });
}

/// A terminal that stopped reading kept its place in the session for as long
/// as it did not read: its writer was blocked, so the Host never let it go
/// and the session never reached its reconnect grace.
#[test]
fn a_slow_terminal_is_cut_off_without_stalling_the_other() {
    let f = Fixture::new();
    let mut r = Running::start_with(&f.paths, "1.0", f.mock_config(scenario()), fast(), |o| {
        o.outbox_limit = 1 << 20;
    });
    let mut a = terminal(&f);
    let id = a.new_session(&f.ws);

    // A terminal that joins and then never reads again.
    let stuck = ipc::connect(&f.paths, "1.0", "", None).expect("connect");
    let lines = [
        json!({ "jsonrpc": "2.0", "id": 1, "method": "initialize",
                "params": { "protocolVersion": 1, "clientCapabilities": {} } }),
        json!({ "jsonrpc": "2.0", "id": 2, "method": "session/load",
                "params": { "sessionId": id, "cwd": f.ws, "mcpServers": [] } }),
    ];
    for line in lines {
        (&stuck.socket)
            .write_all(format!("{line}\n").as_bytes())
            .expect("write");
    }
    wait_for("the stuck terminal to join", || {
        status(&mut a, &id)["attachments"] == 2
    });

    let started = Instant::now();
    assert_eq!(a.prompt(&id, "big"), "end_turn");
    assert!(started.elapsed() < Duration::from_secs(5), "a was held up");
    wait_for("the stuck terminal to be let go", || {
        status(&mut a, &id)["attachments"] == 1
    });

    // It comes back and resyncs from what the journal kept, told that the
    // start is missing.
    let mut b = terminal(&f);
    let joined = load(&mut b, &f, &id);
    assert_eq!(joined["_meta"]["com.subagent/historyTruncated"], true);
    let text = b.text();
    assert!(
        !text.is_empty() && text.len() <= 256 << 10,
        "{}",
        text.len()
    );
    drop(stuck);
    r.shut();
}

/// The real `sub-next host`, killed mid-turn and started again.
struct HostProcess(Child);

impl HostProcess {
    fn start(f: &Fixture) -> Self {
        Self::start_with(f, |_| {})
    }

    fn start_with(f: &Fixture, configure: impl FnOnce(&mut Command)) -> Self {
        let exe = build(&["-p", "sub", "--bin", "sub-next"]);
        let run = f
            .paths
            .socket
            .parent()
            .and_then(|p| p.parent())
            .expect("run");
        let mut command = Command::new(exe);
        configure(&mut command);
        let child = command
            .args(["host", "--config"])
            .arg(&f.config)
            .env("HOME", f.dir.path())
            .env("LOCALAPPDATA", f.dir.path())
            .env("XDG_RUNTIME_DIR", run)
            .env("XDG_CONFIG_HOME", f.dir.path().join("xdg"))
            .env_remove("SUB2AGENT_CONFIG")
            .stdin(Stdio::null())
            .spawn()
            .expect("host");
        wait_for("the Host to answer", || {
            ipc::ping(&f.paths, Duration::from_secs(1)).is_ok()
        });
        Self(child)
    }
}

impl Drop for HostProcess {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

#[test]
fn host_restart_marks_the_task_interrupted_and_never_reruns_it() {
    let f = Fixture::new();
    f.write_mock_config(json!({ "turns": [
        { "match": "slow", "steps": [{ "sleep_ms": 1500 }, { "text": "ran:{{prompt}}" }] },
        { "match": "", "steps": [{ "text": "echo:{{prompt}}" }] }
    ] }));
    let version = sub_host::VERSION;
    let first = HostProcess::start(&f);
    let mut a = Client::dial(&f.paths, version, "");
    a.init(true);
    let id = a.new_session(&f.ws);
    a.prompt(&id, "hello");
    let old = status(&mut a, &id)["generation"].clone();
    let mut retry = prompt_params(&id, "slow once");
    retry["_meta"] = json!({ "com.subagent/operationId": "op1", "com.subagent/generation": old });
    a.call("session/prompt", retry.clone());
    wait_for("the turn to run", || {
        status(&mut a, &id)["activity"] == "running"
    });
    drop(first); // SIGKILL: no clean shutdown
    a.hang_up();

    let _second = HostProcess::start(&f);
    let mut b = Client::dial(&f.paths, version, "");
    b.init(true);
    let seen = status(&mut b, &id);
    assert_eq!(seen["runtime"], "unloaded");
    assert_eq!(seen["lastOutcome"], "interrupted");
    // The old handle is gone.
    let stale = json!({ "sessionId": id, "generation": old });
    assert_eq!(
        reason(&b.err("_com.subagent/session/attach", stale)),
        "staleGeneration"
    );
    load(&mut b, &f, &id);
    // A blind retry of the interrupted input is refused, not run again.
    assert_eq!(reason(&b.err("session/prompt", retry)), "staleGeneration");
    b.prompt(&id, "fresh");
    let text = b.text();
    assert!(!text.contains("ran:slow once"), "{text}");
    assert!(text.contains("echo:fresh"), "{text}");
}

#[test]
fn shutdown_does_not_wait_for_an_idle_terminal_to_disconnect() {
    let (f, r) = host_with(fast());
    let mut idle = terminal(&f);
    let id = idle.new_session(&f.ws);
    assert_eq!(idle.prompt(&id, "first"), "end_turn");
    r.stop.stop();
    let deadline = Instant::now() + STEP;
    while !r.finished() && Instant::now() < deadline {
        std::thread::sleep(Duration::from_millis(20));
    }
    let finished = r.finished();
    drop(idle);
    assert!(finished, "Host shutdown blocked on an idle socket read");
}

#[test]
fn stop_acknowledgement_survives_the_host_closing_its_socket() {
    let f = Fixture::new();
    let r = Running::start(&f.paths, "1.0", f.mock_config(echo()), fast());
    let reply = ipc::stop(&f.paths).expect("read the only stop reply");
    assert_eq!(reply.version, "1.0");
    assert!(!f.paths.socket.exists());
    wait_for("the stopped Host to exit", || r.finished());
}

#[test]
fn completed_ping_releases_its_socket_while_the_host_keeps_running() {
    use socket2::{Domain, SockAddr, Socket, Type};
    use std::io::{BufRead, BufReader};
    let (f, _r) = host_with(fast());
    let socket = Socket::new(Domain::UNIX, Type::STREAM, None).expect("socket");
    socket
        .connect(&SockAddr::unix(&f.paths.socket).unwrap())
        .expect("connect");
    socket
        .set_read_timeout(Some(Duration::from_secs(2)))
        .unwrap();
    ipc::write_json(&socket, &json!({"sub2agentHost":1,"op":"ping"})).expect("ping");
    let mut input = BufReader::new(socket);
    let mut line = String::new();
    input.read_line(&mut line).expect("reply");
    assert_eq!(serde_json::from_str::<Value>(&line).unwrap()["ok"], true);
    assert_eq!(input.read_line(&mut line).expect("EOF after reply"), 0);
}

#[cfg(unix)]
fn host_with_agent_ignoring_eof(f: &Fixture) -> Running {
    let mut cfg = f.mock_config(scenario());
    cfg.local.agents[0].command = vec![
        "/bin/sh".into(),
        "-c".into(),
        r#"
        read -r init
        echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}'
        read -r new
        echo $$ > agent.pid
        echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"native"}}'
        exec sleep 30
        "#
        .into(),
    ];
    let mut timers = fast();
    timers.stop_grace = Duration::from_millis(300);
    Running::start(&f.paths, "1.0", cfg, timers)
}

/// A fresh `sub -r` after `sub host stop` used to connect to the dying
/// generation and fail with "Local Host hello: Connection reset by peer".
#[cfg(unix)]
#[test]
fn host_stop_releases_endpoint_before_acknowledging() {
    let f = Fixture::new();
    let old = host_with_agent_ignoring_eof(&f);
    let mut c = terminal(&f);
    let id = c.new_session(&f.ws);
    c.hang_up();
    wait_for("client to detach", || old.host.busy_count() == 0);
    ipc::stop(&f.paths).expect("stop");

    let listener = ipc::listen(&f.paths).expect("old Host still owns the endpoint");
    let _new = Running::on(listener, "1.0", f.mock_config(echo()), fast(), None);
    let mut resumed = terminal(&f);
    load(&mut resumed, &f, &id);
    resumed.prompt(&id, "fresh");
    assert!(resumed.text().contains("echo:fresh"));
}

/// A detached process may stop reading stdin. The Local Host must not
/// exit before its cleanup worker has reaped the old process.
#[cfg(unix)]
#[test]
fn host_shutdown_waits_for_already_closed_agents_which_ignore_eof() {
    let f = Fixture::new();
    let mut host = host_with_agent_ignoring_eof(&f);
    let mut c = terminal(&f);
    let id = c.new_session(&f.ws);
    let pid = std::fs::read_to_string(Path::new(&f.ws).join("agent.pid")).expect("pid");
    c.ok("session/close", json!({"sessionId":id}));
    host.shut();
    let alive = Command::new("kill")
        .args(["-0", pid.trim()])
        .output()
        .unwrap()
        .status
        .success();
    if alive {
        // Keep the failing version of this test from leaving a child behind.
        std::thread::sleep(Duration::from_secs(1));
    }
    assert!(!alive, "Host shut down before reaping the agent");
}

#[cfg(unix)]
#[test]
fn local_agents_do_not_inherit_host_credentials_or_worker_scope() {
    let fixture = Fixture::new();
    let agent = r#"
        read -r init
        echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}'
        read -r new
        if [ -n "$SUB2AGENT_TOKEN" ] || [ -n "$SUB2AGENT_HOST_CLOUD_SCOPE" ]; then
            echo inherited > leaked
        fi
        echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"native"}}'
        cat >/dev/null
    "#;
    let cfg = format!(
        "default_agent = \"mock\"\n[[local.agents]]\nid = \"mock\"\ncommand = {}\n",
        json!(["/bin/sh", "-c", agent])
    );
    std::fs::write(&fixture.config, cfg).expect("config");
    let _host = HostProcess::start_with(&fixture, |cmd| {
        cmd.env("SUB2AGENT_TOKEN", "test-fixture")
            .env("SUB2AGENT_HOST_CLOUD_SCOPE", "test-scope");
    });
    let mut c = Client::dial(&fixture.paths, sub_host::VERSION, "local:mock");
    c.init(true);
    c.new_session(&fixture.ws);
    assert!(!Path::new(&fixture.ws).join("leaked").exists());
}

#[test]
fn a_late_connection_cannot_start_work_after_host_shutdown() {
    let (f, mut r) = host_with(fast());
    r.shut();
    let conn = r.host.connect("local:mock");
    r.host.receive(
        conn.id,
        br#"{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}"#,
    );
    let new = json!({
        "jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":f.ws,"mcpServers":[]}
    });
    r.host.receive(conn.id, new.to_string().as_bytes());
    let live = r.host.live_count();
    r.host.shutdown();
    assert_eq!(live, 0);
}

/// If a source fails to confirm its agent exited, stop must not tell the
/// caller that cleanup succeeded. Keep real IPC and a real child, withholding
/// just the terminal event from the Host.
#[test]
fn host_stop_reports_unconfirmed_process_cleanup() {
    use std::sync::Arc;
    use sub_host::agents::Agent;
    use sub_host::runtime::{Event, Log, Sink};
    use sub_host::{Link, Source};
    use sub_wire::config::ClientConfig;

    struct MissingExit;
    impl Source for MissingExit {
        fn name(&self) -> &str {
            "local"
        }

        fn agents(&self, cfg: &ClientConfig) -> Vec<Agent> {
            hermetic().agents(cfg)
        }

        fn start(
            &self,
            agent: &Agent,
            workspace: &str,
            version: &str,
            log: Log,
            sink: Sink,
        ) -> Result<Box<dyn Link>, String> {
            let filter = Arc::new(move |event| {
                if !matches!(event, Event::Exited(_)) {
                    sink(event);
                }
            });
            hermetic().start(agent, workspace, version, log, filter)
        }
    }

    let f = Fixture::new();
    let host = Running::start_with(&f.paths, "1.0", f.mock_config(echo()), fast(), |o| {
        o.sources = vec![Arc::new(MissingExit)];
        o.timers.stop_grace = Duration::from_millis(50);
    });
    let mut c = terminal(&f);
    c.new_session(&f.ws);
    c.hang_up();
    wait_for("client to leave", || host.host.busy_count() == 0);
    let err = ipc::stop(&f.paths).expect_err("reported clean shutdown without an exit event");
    assert!(err.to_string().contains("agent cleanup"), "{err}");
    wait_for("Host exit", || host.finished());
    assert!(!f.paths.socket.exists());
}
