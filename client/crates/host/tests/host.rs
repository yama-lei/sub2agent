//! Run a real Host and mock agent over the local socket.

// clippy.toml allows these in test functions only, not in their helpers.
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod common;

use std::path::Path;
use std::time::Duration;

use common::*;
use serde_json::{Value, json};
use sub_host::ipc::{self, IpcError};
#[cfg(unix)]
use sub_host::paths::Paths;

fn host(scenario: Value) -> (Fixture, Running) {
    let f = Fixture::new();
    std::fs::create_dir_all(Path::new(&f.ws).join("child")).expect("child");
    let r = Running::start(&f.paths, "1.0", f.mock_config(scenario), fast());
    (f, r)
}

fn code(e: &Value) -> i64 {
    e["code"].as_i64().unwrap_or_default()
}

#[test]
fn local_host_runs_agent_in_session_workspace() {
    let (f, _r) = host(echo());
    let mut c = Client::dial(&f.paths, "1.0", "");
    c.init(false);
    let child = Path::new(&f.ws).join("child").display().to_string();
    let id = c.new_session(&child);
    assert_eq!(c.prompt(&id, "hi"), "end_turn");
    let updates: Vec<_> = c
        .seen
        .iter()
        .filter(|v| v["method"] == "session/update")
        .cloned()
        .collect();
    assert_eq!(c.text(), format!("echo:hi@{child}"));
    for u in updates {
        assert_eq!(
            u["params"]["sessionId"],
            json!(id),
            "update under the Host id"
        );
    }
}

#[test]
fn local_host_lists_sessions_by_exact_workspace() {
    let (f, _r) = host(echo());
    let mut a = Client::dial(&f.paths, "1.0", "");
    a.init(false);
    let parent = a.new_session(&f.ws);
    let child_dir = Path::new(&f.ws).join("child").display().to_string();
    let child = a.new_session(&child_dir);
    let mut b = Client::dial(&f.paths, "1.0", "");
    b.init(false);
    assert_eq!(list_ids(&mut b, &f.ws), [parent]);
    assert_eq!(list_ids(&mut b, &child_dir), [child]);
    assert_eq!(
        list_ids(&mut a, &format!("{}{}", f.ws, std::path::MAIN_SEPARATOR)),
        list_ids(&mut b, &f.ws)
    );
    let all = b.ok("session/list", json!({}));
    assert_eq!(all["sessions"].as_array().map(Vec::len), Some(2));
    let e = b.err("session/list", json!({ "cwd": "relative" }));
    assert_eq!(code(&e), -32602);
}

fn ask() -> Value {
    json!({ "turns": [{ "match": "ask", "steps": [
        { "update": { "sessionUpdate": "tool_call", "toolCallId": "t1", "title": "Deploy", "kind": "execute" } },
        { "permission": {
            "tool_call": { "toolCallId": "t1" },
            "options": [
                { "optionId": "allow", "name": "Allow", "kind": "allow_once" },
                { "optionId": "deny", "name": "Deny", "kind": "reject_once" }
            ],
            "on": { "allow": [{ "text": "allowed" }], "deny": [{ "text": "denied" }], "cancelled": [{ "text": "aborted" }] }
        } }
    ] }, { "match": "", "steps": [{ "text": "echo:{{prompt}}@{{cwd}}" }] }] })
}

#[test]
fn local_host_forwards_permission_to_owner() {
    let (f, _r) = host(ask());
    let mut c = Client::dial(&f.paths, "1.0", "");
    c.init(false);
    let id = c.new_session(&f.ws);
    let p = c.send_prompt(&id, "ask");
    let asked = c.take("permission", |v| {
        is_request(v, "session/request_permission")
    });
    assert_eq!(asked["params"]["sessionId"], json!(id), "names the Host id");
    c.answer(
        &asked["id"],
        json!({ "outcome": { "outcome": "selected", "optionId": "allow" } }),
    );
    c.reply(p).expect("prompt");
    assert_eq!(c.text(), "allowed");
}

#[test]
fn local_host_load_replays_under_host_id() {
    let (f, r) = host(echo());
    let mut a = Client::dial(&f.paths, "1.0", "");
    a.init(false);
    let id = a.new_session(&f.ws);
    a.prompt(&id, "first task\nsecond line");
    a.hang_up();
    wait_for("the session to unload", || r.host.live_count() == 0);

    let mut b = Client::dial(&f.paths, "1.0", "");
    b.init(false);
    let other = json!({ "sessionId": id, "cwd": Path::new(&f.ws).join("child").display().to_string(), "mcpServers": [] });
    assert_eq!(code(&b.err("session/load", other)), -32002);
    b.ok(
        "session/load",
        json!({ "sessionId": id, "cwd": f.ws, "mcpServers": [] }),
    );
    assert!(b.text().contains("echo:first task"), "replayed");
    for u in b.seen.iter().filter(|v| v["method"] == "session/update") {
        assert_eq!(
            u["params"]["sessionId"],
            json!(id),
            "replay under the Host id"
        );
    }
    b.prompt(&id, "again");
    let list = b.ok("session/list", json!({ "cwd": f.ws }));
    assert_eq!(list["sessions"][0]["title"], "first task");
    let unknown = json!({ "sessionId": "s_nope", "cwd": f.ws, "mcpServers": [] });
    assert_eq!(code(&b.err("session/load", unknown)), -32002);
}

#[cfg(unix)]
#[test]
fn local_host_agent_exit_interrupts_task() {
    // The agent writes its pid and is then killed mid-turn.
    let f = Fixture::new();
    let mut cfg = f
        .mock_config(json!({ "turns": [{ "match": "", "steps": [{ "wait_for_cancel": true }] }] }));
    let pid_file = f.dir.path().join("agent.pid");
    let program = cfg.local.agents[0].command.join("' '");
    cfg.local.agents[0].command = vec![
        "/bin/sh".into(),
        "-c".into(),
        format!("echo $$ > '{}'; exec '{program}'", pid_file.display()),
    ];
    let _r = Running::start(&f.paths, "1.0", cfg, fast());
    let mut c = Client::dial(&f.paths, "1.0", "");
    c.init(true);
    let id = c.new_session(&f.ws);
    let p = c.send_prompt(&id, "work");
    wait_for("the turn to start", || {
        c.gets_within(Duration::from_millis(50), |v| {
            v["params"]["update"]["sessionUpdate"] == "user_message_chunk"
        })
    });
    let pid = std::fs::read_to_string(&pid_file).expect("pid");
    let killed = std::process::Command::new("kill")
        .args(["-9", pid.trim()])
        .status()
        .expect("kill");
    assert!(killed.success());
    let e = c.reply(p).expect_err("prompt survived the agent's exit");
    assert!(
        e["message"]
            .as_str()
            .unwrap_or_default()
            .contains("was interrupted"),
        "{e}"
    );
    let st = c.ok("_com.subagent/session/status", json!({ "sessionId": id }));
    assert_eq!(st["runtime"], "interrupted");
    assert_eq!(st["lastOutcome"], "interrupted");
}

#[test]
fn local_host_extensions_need_opt_in() {
    let (f, _r) = host(echo());
    let mut plain = Client::dial(&f.paths, "1.0", "");
    plain.init(false);
    let e = plain.err("_com.subagent/agents/list", json!({ "cwd": f.ws }));
    assert_eq!(code(&e), -32601);
    let mut c = Client::dial(&f.paths, "1.0", "");
    c.init(true);
    let list = c.ok("_com.subagent/agents/list", json!({ "cwd": f.ws }));
    let find = |id: &str| {
        list["agents"]
            .as_array()
            .expect("agents")
            .iter()
            .find(|a| a["id"] == id)
            .cloned()
            .expect(id)
    };
    assert_eq!(find("local:mock")["availability"]["available"], true);
    let codex = find("local:codex");
    assert_eq!(codex["availability"]["available"], false);
    assert!(
        codex["availability"]["reason"]
            .as_str()
            .expect("reason")
            .contains("npm install")
    );
    let e = c.err(
        "session/new",
        json!({ "cwd": f.ws, "mcpServers": [], "_meta": { "com.subagent/agentId": "local:codex" } }),
    );
    assert_eq!(code(&e), -32090);
    assert_eq!(e["data"]["reason"], "providerUnavailable");
}

#[test]
fn local_host_refuses_requests_before_initialize() {
    let (f, _r) = host(echo());
    let mut c = Client::dial(&f.paths, "1.0", "");
    let e = c.err("session/new", json!({ "cwd": f.ws, "mcpServers": [] }));
    assert_eq!(code(&e), -32600);
}

/// Dials as a client of `mine` that may start a Host of its own version.
/// Returns the connection's Host version and the Host it started, if any.
fn dial_as(
    f: &Fixture,
    mine: &str,
) -> (Result<sub_host::ipc::Connection, IpcError>, Option<Running>) {
    let started = std::sync::Mutex::new(None);
    let start = || -> std::io::Result<()> {
        let listener = ipc::listen(&f.paths).map_err(|e| std::io::Error::other(e.to_string()))?;
        let r = Running::on(listener, mine, f.mock_config(echo()), fast(), None);
        *started.lock().expect("lock") = Some(r);
        Ok(())
    };
    let conn = ipc::connect(&f.paths, mine, "", Some(&start));
    (conn, started.into_inner().expect("lock"))
}

/// An upgraded client was refused for as long as the old version's Host
/// lived, and the user had to stop it by hand.
#[test]
fn an_idle_host_of_an_older_version_is_replaced() {
    let (f, old) = host(echo());
    let (conn, new) = dial_as(&f, "2.0.0");
    assert_eq!(conn.expect("connect").reply.version, "2.0.0");
    assert!(new.is_some());
    wait_for("the old Host to stop", || old.finished());
}

/// Upgrading must not cut a conversation that another terminal has open.
#[test]
fn a_busy_host_of_another_version_is_shared() {
    let (f, r) = host(echo());
    let mut old = Client::dial(&f.paths, "1.0", "");
    old.init(false);
    let id = old.new_session(&f.ws);

    let (conn, started) = dial_as(&f, "2.0.0");
    let mut new = Client::from(conn.expect("connect"));
    assert!(started.is_none(), "started a second Host");
    new.init(false);
    let other = new.new_session(&f.ws);
    new.prompt(&other, "new");
    assert_eq!(new.text(), format!("echo:new@{}", f.ws));
    old.prompt(&id, "old");
    assert_eq!(old.text(), format!("echo:old@{}", f.ws));
    assert!(!r.finished());
}

/// A client that has not opened a session yet is not idle either.
#[test]
fn a_host_with_a_client_but_no_session_is_shared() {
    let (f, r) = host(echo());
    let mut old = Client::dial(&f.paths, "1.0", "");
    old.init(false);
    let (conn, started) = dial_as(&f, "2.0.0");
    conn.expect("connect");
    assert!(started.is_none());
    old.new_session(&f.ws);
    assert!(!r.finished());
}

/// A terminal still open from before the upgrade must not undo it.
#[test]
fn a_newer_host_is_shared_and_never_replaced() {
    let f = Fixture::new();
    let r = Running::start(&f.paths, "0.10.0", f.mock_config(echo()), fast());
    let (conn, started) = dial_as(&f, "0.9.9");
    assert_eq!(conn.expect("connect").reply.version, "0.10.0");
    assert!(started.is_none());
    assert!(!r.finished());
}

/// Two clients that upgrade at once agree on a Host: the second one's stop
/// must not hit the Host that the first has just started.
#[test]
fn a_stop_meant_for_an_older_host_spares_its_successor() {
    let (f, r) = host(echo());
    let err = ipc::replace(&f.paths, "0.9").expect_err("refused");
    assert!(err.to_string().contains("version"), "{err}");
    assert!(!r.finished());
    ipc::replace(&f.paths, "1.0").expect("stop");
    wait_for("the Host to stop", || r.finished());
}

/// Released Hosts take their own version only, so a client of another
/// version speaks as one of theirs. Without a common protocol it gives up.
#[test]
fn a_released_host_that_wants_its_own_version_is_shared_while_busy() {
    use std::io::{BufRead, BufReader};
    use sub_host::ipc::{Hello, HelloReply, PROTOCOL_VERSION};

    for proto in [PROTOCOL_VERSION, PROTOCOL_VERSION + 1] {
        let f = Fixture::new();
        let listener = std::sync::Arc::new(ipc::listen(&f.paths).expect("listen"));
        let host = {
            let listener = listener.clone();
            std::thread::spawn(move || {
                while let Ok(socket) = listener.accept() {
                    let mut line = String::new();
                    // Nothing comes from a connection that only wakes accept.
                    if BufReader::new(&socket).read_line(&mut line).unwrap_or(0) == 0 {
                        continue;
                    }
                    let hello: Hello = serde_json::from_str(&line).expect("hello");
                    let error = match hello.op.as_str() {
                        "ping" => "",
                        "stop" => "sessions are live: close them first",
                        _ if hello.proto == proto && hello.version == "0.2.1" => "",
                        _ => "version mismatch",
                    };
                    let reply = HelloReply {
                        proto,
                        version: "0.2.1".into(),
                        ok: error.is_empty(),
                        error: error.into(),
                        live: 1,
                    };
                    ipc::write_json(&socket, &reply).expect("reply");
                }
            })
        };
        let (conn, started) = dial_as(&f, "0.2.3");
        assert!(started.is_none());
        if proto == PROTOCOL_VERSION {
            assert_eq!(conn.expect("connect").reply.version, "0.2.1");
        } else {
            let err = conn.err().expect("refused");
            assert!(matches!(&err, IpcError::Version { running, .. } if running == "0.2.1"));
            assert!(err.to_string().contains("sub host stop"));
        }
        listener.wake();
        host.join().expect("host");
    }
}

#[test]
fn local_host_concurrent_connect_shares_one_host() {
    let f = Fixture::new();
    let cfg = f.mock_config(echo());
    let started = std::sync::Mutex::new(Vec::new());
    std::thread::scope(|s| {
        let clients: Vec<_> = (0..8)
            .map(|_| {
                s.spawn(|| {
                    let start = || -> std::io::Result<()> {
                        match ipc::listen(&f.paths) {
                            Err(IpcError::Running) => Ok(()),
                            Err(e) => Err(std::io::Error::other(e.to_string())),
                            Ok(listener) => {
                                let r = Running::on(listener, "1.0", cfg.clone(), fast(), None);
                                started.lock().expect("lock").push(r);
                                Ok(())
                            }
                        }
                    };
                    ipc::connect(&f.paths, "1.0", "", Some(&start)).map(drop)
                })
            })
            .collect();
        for c in clients {
            c.join().expect("thread").expect("connect");
        }
    });
    assert_eq!(started.lock().expect("lock").len(), 1, "one Host");
}

#[cfg(unix)]
#[test]
fn local_host_replaces_stale_socket() {
    let f = Fixture::new();
    sub_host::paths::private_run_dir(&f.paths.run_dir).expect("run dir");
    // A Host that died left its socket behind.
    let stale = std::os::unix::net::UnixListener::bind(&f.paths.socket).expect("bind");
    drop(stale);
    assert!(f.paths.socket.exists());
    let _r = Running::start(&f.paths, "1.0", f.mock_config(echo()), fast());
    ipc::ping(&f.paths, Duration::from_secs(1)).expect("new Host answers");
    assert!(matches!(ipc::listen(&f.paths), Err(IpcError::Running)));
}

#[test]
fn local_host_refuses_non_socket_at_socket_path() {
    let f = Fixture::new();
    sub_host::paths::private_run_dir(&f.paths.run_dir).expect("run dir");
    std::fs::write(&f.paths.socket, "keep me").expect("file");
    let err = ipc::listen(&f.paths).err().expect("refused");
    assert!(err.to_string().contains("not a socket"), "{err}");
    assert_eq!(
        std::fs::read_to_string(&f.paths.socket).expect("kept"),
        "keep me"
    );
}

#[cfg(unix)]
#[test]
fn local_host_refuses_shared_run_dir() {
    use std::os::unix::fs::PermissionsExt;
    let f = Fixture::new();
    std::fs::create_dir_all(&f.paths.run_dir).expect("dir");
    std::fs::set_permissions(&f.paths.run_dir, std::fs::Permissions::from_mode(0o777))
        .expect("chmod");
    let err = ipc::listen(&f.paths).err().expect("refused");
    assert!(err.to_string().contains("open to other users"), "{err}");
    let err = ipc::ping(&f.paths, Duration::from_secs(1)).expect_err("refused");
    assert!(err.to_string().contains("open to other users"), "{err}");
}

#[cfg(unix)]
#[test]
fn local_host_paths_differ_per_config() {
    let run = std::path::PathBuf::from("/run/user/1000/sub2agent");
    let a = Paths::in_run_dir(
        "/home/u/.config/sub2agent/config.toml".as_ref(),
        run.clone(),
    )
    .expect("a");
    let b = Paths::in_run_dir("/home/u/other/config.toml".as_ref(), run).expect("b");
    assert_ne!(a.socket, b.socket);
    assert_ne!(a.state, b.state);
    assert_eq!(
        a.state,
        std::path::Path::new("/home/u/.config/sub2agent/host")
    );
    // The name the Go Host uses for the same config.
    assert_eq!(
        a.socket,
        std::path::Path::new("/run/user/1000/sub2agent/ad336204e5cc8617.sock")
    );
}

#[test]
fn local_host_idle_exit() {
    let f = Fixture::new();
    let r = Running::with_idle(
        &f.paths,
        "1.0",
        f.mock_config(echo()),
        fast(),
        Some(Duration::from_millis(200)),
    );
    wait_for("the idle Host to exit", || r.finished());
    assert!(!f.paths.socket.exists(), "socket removed");
}

#[test]
fn local_host_stop_refused_while_sessions_live() {
    let (f, r) = host(echo());
    let mut c = Client::dial(&f.paths, "1.0", "");
    c.init(false);
    c.new_session(&f.ws);
    let err = ipc::stop(&f.paths).expect_err("refused");
    assert!(err.to_string().contains("sessions are live"), "{err}");
    c.hang_up();
    wait_for("the session to unload", || r.host.live_count() == 0);
    ipc::stop(&f.paths).expect("stop");
    wait_for("the Host to stop", || r.finished());
}

/// codex keeps no history of a thread without a turn, so loading such a
/// session must start the harness afresh (live run, 2026-12-12).
#[test]
fn local_host_loads_session_that_never_ran() {
    let (f, r) = host(echo());
    let mut a = Client::dial(&f.paths, "1.0", "");
    a.init(false);
    let id = a.new_session(&f.ws);
    a.hang_up();
    wait_for("the session to unload", || r.host.live_count() == 0);
    // The agent forgets it, as codex does.
    let _ = std::fs::remove_dir_all(f.dir.path().join("mock-state"));

    let mut b = Client::dial(&f.paths, "1.0", "");
    b.init(false);
    b.ok(
        "session/load",
        json!({ "sessionId": id, "cwd": f.ws, "mcpServers": [] }),
    );
    b.prompt(&id, "now");
    assert_eq!(b.text(), format!("echo:now@{}", f.ws));
    assert_eq!(list_ids(&mut b, &f.ws), [id]);
}

#[test]
fn listener_close_twice_keeps_newer_host_socket() {
    let f = Fixture::new();
    let old = ipc::listen(&f.paths).expect("listen");
    old.close();
    let _r = Running::start(&f.paths, "1.0", f.mock_config(echo()), fast());
    old.close(); // e.g. serve and its caller both closing
    drop(old);
    ipc::ping(&f.paths, Duration::from_secs(1)).expect("the newer Host's socket stays");
}

/// A session kept only for a reconnect is not in use: `host stop` after the
/// editor quit was refused until the grace ran out (go_client_with_rust_host).
#[test]
fn local_host_stop_allowed_when_kept_sessions_are_unused() {
    let f = Fixture::new();
    let mut timers = fast();
    timers.reconnect = Duration::from_secs(60);
    timers.unload = Duration::from_secs(60);
    let r = Running::start(&f.paths, "1.0", f.mock_config(echo()), timers);
    let mut c = Client::dial(&f.paths, "1.0", "");
    c.init(false);
    let id = c.new_session(&f.ws);
    c.prompt(&id, "hi");
    c.hang_up();
    wait_for("the client to leave", || r.host.busy_count() == 0);
    assert_eq!(r.host.live_count(), 1, "kept for a reconnect");
    ipc::stop(&f.paths).expect("stop");
    wait_for("the Host to stop", || r.finished());
}

/// The system may clear the run folder under a running Host (at logout, or
/// a /tmp cleaner). A stop then woke nothing: the Host could no longer be
/// stopped, by a signal or when idle.
#[test]
fn local_host_stops_after_its_socket_file_is_removed() {
    let f = Fixture::new();
    let r = Running::start(&f.paths, "1.0", f.mock_config(echo()), fast());
    std::fs::remove_file(&f.paths.socket).expect("remove socket");
    r.stop.stop();
    wait_for("the Host to stop", || r.finished());
}

#[test]
fn local_host_idles_out_after_its_socket_file_is_removed() {
    let f = Fixture::new();
    let r = Running::with_idle(
        &f.paths,
        "1.0",
        f.mock_config(echo()),
        fast(),
        Some(Duration::from_millis(200)),
    );
    std::fs::remove_file(&f.paths.socket).expect("remove socket");
    wait_for("the idle Host to exit", || r.finished());
}

#[test]
fn sibling_configs_never_share_a_session_index_or_log() {
    let dir = tempfile::tempdir().unwrap();
    let mut used = std::collections::HashSet::new();
    for name in ["config.toml", "work.toml", "home.toml", "工作.toml"] {
        let p =
            sub_host::paths::Paths::in_run_dir(&dir.path().join(name), "/tmp/run".into()).unwrap();
        for path in [p.log(), p.index(), p.socket, p.lock] {
            assert!(used.insert(path.clone()), "another profile uses {path:?}");
        }
        if name == "config.toml" {
            assert_eq!(p.state, dir.path().join("host"));
        }
    }
}

/// "agent exited" was all the user learned; the reason was in a log.
#[cfg(unix)]
#[test]
fn an_agent_that_dies_at_the_start_says_why() {
    let f = Fixture::new();
    let mut cfg = f.mock_config(echo());
    let script = "printf 'starting\\nerror: \\033[31mno such profile\\n\\n' >&2; exit 3";
    cfg.local.agents[0].command = vec!["/bin/sh".into(), "-c".into(), script.into()];
    let _r = Running::start(&f.paths, "1.0", cfg, fast());
    let mut c = Client::dial(&f.paths, "1.0", "");
    c.init(true);
    let e = c.err("session/new", json!({ "cwd": f.ws, "mcpServers": [] }));
    let why = e["message"].as_str().unwrap_or_default();
    assert!(why.contains("exit status: 3"), "{why}");
    assert!(why.contains("(its log: error: no such profile)"), "{why}");
    assert!(!why.contains('\u{1b}'), "{why}");
}
