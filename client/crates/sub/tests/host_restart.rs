//! Exercise the Rust Local Host across real process restarts and editor connections.

// clippy.toml allows these in test functions only, not in their helpers.
#![allow(clippy::unwrap_used, clippy::expect_used)]
#![cfg(unix)]

use std::io::{BufRead, BufReader, Write};
use std::path::{Path, PathBuf};
use std::process::{Child, ChildStdin, Command, Stdio};
use std::sync::OnceLock;
use std::sync::mpsc::{Receiver, channel};
use std::time::{Duration, Instant};

use serde_json::{Value, json};

const STEP: Duration = Duration::from_secs(15);

fn sub() -> &'static str {
    env!("CARGO_BIN_EXE_sub-next")
}

fn mock_agent() -> PathBuf {
    static AGENT: OnceLock<PathBuf> = OnceLock::new();
    AGENT
        .get_or_init(|| {
            let sub = Path::new(sub());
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

/// A config, a private HOME and runtime folder, and a workspace.
struct Env {
    dir: tempfile::TempDir,
    config: PathBuf,
    ws: String,
}

impl Env {
    fn new() -> Self {
        let dir = tempfile::Builder::new()
            .prefix("g")
            .tempdir_in("/tmp")
            .expect("dir");
        let config = dir.path().join("cfg/config.toml");
        std::fs::create_dir_all(dir.path().join("cfg")).expect("cfg");
        std::fs::create_dir_all(dir.path().join("ws")).expect("ws");
        let scenario = dir.path().join("scenario.json");
        let echo = json!({
            "state_dir": dir.path().join("mock-state"),
            "turns": [{ "match": "", "steps": [{ "text": "echo:{{prompt}}" }] }],
        });
        std::fs::write(&scenario, echo.to_string()).expect("scenario");
        let command = [
            mock_agent().display().to_string(),
            "--scenario".into(),
            scenario.display().to_string(),
        ];
        let text = format!(
            "default_agent = \"mock\"\n\n[[local.agents]]\nid = \"mock\"\nname = \"Mock\"\ncommand = {}\n",
            serde_json::to_string(&command).expect("json")
        );
        std::fs::write(&config, text).expect("config");
        let ws = dir
            .path()
            .join("ws")
            .canonicalize()
            .expect("ws")
            .display()
            .to_string();
        Self { dir, config, ws }
    }

    fn command(&self, program: &Path) -> Command {
        let mut cmd = Command::new(program);
        cmd.env("HOME", self.dir.path())
            .env("XDG_RUNTIME_DIR", self.dir.path().join("run"))
            .env("XDG_CONFIG_HOME", self.dir.path().join("xdg"))
            .env_remove("SUB2AGENT_CONFIG");
        cmd
    }

    /// `<program> host --config ...`, serving in the foreground.
    fn host(&self, program: &Path) -> Proc {
        let mut cmd = self.command(program);
        cmd.args(["host", "--config"]).arg(&self.config);
        let proc = Proc::spawn(cmd);
        let deadline = Instant::now() + STEP;
        while !self.answers(program) {
            assert!(Instant::now() < deadline, "the Host did not come up");
            std::thread::sleep(Duration::from_millis(50));
        }
        proc
    }

    fn answers(&self, program: &Path) -> bool {
        let mut cmd = self.command(program);
        cmd.args(["host", "status", "--config"]).arg(&self.config);
        cmd.stdout(Stdio::null()).stderr(Stdio::null());
        cmd.status().is_ok_and(|s| s.success())
    }

    /// `<program> host stop`, then waits for the Host to exit.
    fn stop(&self, program: &Path, mut host: Proc) {
        let mut cmd = self.command(program);
        let out = cmd
            .args(["host", "stop", "--config"])
            .arg(&self.config)
            .output()
            .expect("stop");
        assert!(
            out.status.success(),
            "stop: {}",
            String::from_utf8_lossy(&out.stderr)
        );
        host.wait();
    }

    /// `<program> acp local:mock` on stdio.
    fn acp(&self, program: &Path) -> Proc {
        let mut cmd = self.command(program);
        cmd.args(["acp", "local:mock", "--config"])
            .arg(&self.config);
        Proc::spawn(cmd)
    }

    fn index(&self) -> Value {
        let text =
            std::fs::read_to_string(self.dir.path().join("cfg/host/sessions.json")).expect("index");
        serde_json::from_str(&text).expect("json")
    }
}

/// A child process with line-based stdio.
struct Proc {
    child: Child,
    stdin: Option<ChildStdin>,
    lines: Receiver<Value>,
    seen: Vec<Value>,
    next: i64,
}

impl Proc {
    fn spawn(mut cmd: Command) -> Self {
        cmd.stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::inherit());
        let mut child = cmd.spawn().expect("spawn");
        let stdin = child.stdin.take();
        let stdout = child.stdout.take().expect("stdout");
        let (tx, lines) = channel();
        std::thread::spawn(move || {
            for line in BufReader::new(stdout).lines() {
                let Ok(line) = line else { return };
                if let Ok(v) = serde_json::from_str::<Value>(&line)
                    && tx.send(v).is_err()
                {
                    return;
                }
            }
        });
        Self {
            child,
            stdin,
            lines,
            seen: Vec::new(),
            next: 0,
        }
    }

    fn call(&mut self, method: &str, params: Value) -> Result<Value, Value> {
        self.next += 1;
        let id = self.next;
        let line = json!({ "jsonrpc": "2.0", "id": id, "method": method, "params": params });
        let stdin = self.stdin.as_mut().expect("stdin");
        writeln!(stdin, "{line}").expect("write");
        let deadline = Instant::now() + STEP;
        loop {
            let left = deadline.saturating_duration_since(Instant::now());
            let v = self
                .lines
                .recv_timeout(left)
                .unwrap_or_else(|_| panic!("no answer to {method}"));
            if v["id"] == json!(id) && v.get("method").is_none() {
                return match v.get("error") {
                    Some(e) => Err(e.clone()),
                    None => Ok(v["result"].clone()),
                };
            }
            self.seen.push(v);
        }
    }

    fn ok(&mut self, method: &str, params: Value) -> Value {
        self.call(method, params)
            .unwrap_or_else(|e| panic!("{method}: {e}"))
    }

    fn text(&mut self) -> String {
        let text = self
            .seen
            .iter()
            .filter(|v| v["params"]["update"]["sessionUpdate"] == "agent_message_chunk")
            .filter_map(|v| v["params"]["update"]["content"]["text"].as_str())
            .collect();
        self.seen.clear();
        text
    }

    fn init(&mut self) {
        self.ok(
            "initialize",
            json!({ "protocolVersion": 1, "clientCapabilities": {} }),
        );
    }

    fn prompt(&mut self, id: &str, text: &str) {
        let r = self.ok(
            "session/prompt",
            json!({ "sessionId": id, "prompt": [{ "type": "text", "text": text }] }),
        );
        assert_eq!(r["stopReason"], "end_turn");
    }

    /// Ends stdin, as an editor that quits.
    fn close(&mut self) {
        self.stdin.take();
        self.wait();
    }

    fn wait(&mut self) {
        let deadline = Instant::now() + STEP;
        while self.child.try_wait().expect("wait").is_none() {
            assert!(Instant::now() < deadline, "the process did not exit");
            std::thread::sleep(Duration::from_millis(20));
        }
    }
}

impl Drop for Proc {
    fn drop(&mut self) {
        if self.child.try_wait().ok().flatten().is_none() {
            let _ = Command::new("kill")
                .arg(self.child.id().to_string())
                .status();
            let _ = self.child.wait();
        }
    }
}

#[test]
fn a_second_editor_can_resume_an_existing_session() {
    let host = Path::new(sub());
    let env = Env::new();
    let served = env.host(host);
    let mut a = env.acp(host);
    a.init();
    let id = a.ok("session/new", json!({ "cwd": env.ws, "mcpServers": [] }))["sessionId"]
        .as_str()
        .expect("id")
        .to_string();
    a.prompt(&id, "hello there");
    assert_eq!(a.text(), "echo:hello there");
    a.close();

    let mut b = env.acp(host);
    b.init();
    let list = b.ok("session/list", json!({ "cwd": env.ws }));
    assert_eq!(list["sessions"][0]["sessionId"], json!(id));
    assert_eq!(list["sessions"][0]["title"], "hello there");
    b.ok(
        "session/load",
        json!({ "sessionId": id, "cwd": env.ws, "mcpServers": [] }),
    );
    assert!(b.text().contains("echo:hello there"), "history replayed");
    b.prompt(&id, "again");
    assert_eq!(b.text(), "echo:again");
    b.close();
    env.stop(host, served);
}

/// npm moves the program's folder aside, puts a new one in its place and
/// deletes the old one, all while a Host runs. The Host then started whatever
/// was at that path, or nothing at all.
#[cfg(target_os = "linux")]
#[test]
fn a_host_still_starts_itself_after_its_file_was_replaced() {
    let env = Env::new();
    let package = env.dir.path().join("package");
    let program = package.join("sub");
    std::fs::create_dir(&package).expect("package");
    std::fs::copy(sub(), &program).expect("copy");
    let text = format!(
        "default_agent = \"mock\"\n\n[[local.agents]]\nid = \"mock\"\nname = \"Mock\"\ncommand = {}\n",
        json!([program, "demo-agent"])
    );
    std::fs::write(&env.config, text).expect("config");
    let served = env.host(&program);
    let current = Path::new(sub());
    let aside = env.dir.path().join(".package-old");
    std::fs::rename(&package, &aside).expect("aside");
    std::fs::create_dir(&package).expect("package");
    std::fs::write(&program, "#!/bin/sh\nexit 9\n").expect("write");
    std::fs::set_permissions(
        &program,
        std::os::unix::fs::PermissionsExt::from_mode(0o755),
    )
    .expect("mode");
    std::fs::remove_dir_all(&aside).expect("remove");
    let mut client = env.acp(current);
    client.init();
    client.ok("session/new", json!({ "cwd": env.ws, "mcpServers": [] }));
    client.close();
    env.stop(current, served);
}

#[test]
fn sessions_json_survives_host_restarts() {
    let rust = Path::new(sub());
    let env = Env::new();
    let mut ids: Vec<String> = Vec::new();
    for round in 0..3 {
        let host = rust;
        let served = env.host(host);
        let mut c = env.acp(rust);
        c.init();
        let listed = c.ok("session/list", json!({ "cwd": env.ws }));
        let mut seen: Vec<String> = listed["sessions"]
            .as_array()
            .expect("sessions")
            .iter()
            .map(|s| s["sessionId"].as_str().expect("id").to_string())
            .collect();
        seen.sort();
        let mut want = ids.clone();
        want.sort();
        assert_eq!(seen, want, "round {round} sees what the others wrote");
        for id in &ids {
            c.ok(
                "session/load",
                json!({ "sessionId": id, "cwd": env.ws, "mcpServers": [] }),
            );
            c.prompt(id, &format!("round {round}"));
            c.ok("session/close", json!({ "sessionId": id }));
        }
        let id = c.ok("session/new", json!({ "cwd": env.ws, "mcpServers": [] }))["sessionId"]
            .as_str()
            .expect("id")
            .to_string();
        c.prompt(&id, &format!("made in round {round}"));
        c.ok("session/close", json!({ "sessionId": id }));
        ids.push(id);
        c.close();
        env.stop(host, served);
        let index = env.index();
        assert_eq!(index["version"], 1);
        assert_eq!(index["sessions"].as_array().map(Vec::len), Some(ids.len()));
    }
}

#[test]
fn a_second_host_cannot_serve_the_same_config() {
    let env = Env::new();
    let served = env.host(Path::new(sub()));
    let mut cmd = env.command(Path::new(sub()));
    let out = cmd
        .args(["host", "--config"])
        .arg(&env.config)
        .output()
        .expect("host");
    assert!(!out.status.success());
    let err = String::from_utf8_lossy(&out.stderr);
    assert!(err.contains("already running"), "{err}");
    env.stop(Path::new(sub()), served);
}

/// Two config names can share a directory and workspace. The old shared
/// file has no way to attribute a record to a particular config.
#[test]
fn sibling_configs_keep_their_index_across_restarts() {
    let rust = Path::new(sub());
    let mut env = Env::new();
    let standard = env.config.clone();
    let mut expected = std::collections::HashMap::new();
    for name in ["work.toml", "本地.toml"] {
        std::fs::copy(&standard, standard.with_file_name(name)).expect("profile");
    }
    for name in ["config.toml", "work.toml", "本地.toml"].repeat(2) {
        env.config = standard.with_file_name(name);
        let serving = env.host(rust);
        let mut client = env.acp(rust);
        client.init();
        let list = client.ok("session/list", json!({"cwd":env.ws}));
        let ids: Vec<_> = list["sessions"]
            .as_array()
            .expect("list")
            .iter()
            .map(|row| row["sessionId"].clone())
            .collect();
        if let Some(id) = expected.get(name) {
            assert_eq!(
                ids.as_slice(),
                std::slice::from_ref(id),
                "wrong session for {name}"
            );
        } else {
            assert!(ids.is_empty(), "foreign session in {name}: {ids:?}");
            let created = client.ok("session/new", json!({"cwd":env.ws,"mcpServers":[]}));
            let id = created["sessionId"].as_str().expect("id");
            client.prompt(id, name);
            client.ok("session/close", json!({"sessionId":id}));
            expected.insert(name, created["sessionId"].clone());
        }
        client.close();
        env.stop(rust, serving);
    }
}
