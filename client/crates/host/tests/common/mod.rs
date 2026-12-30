//! A real Host on a real socket, with the real mock agent as its agent, and
//! a line-level ACP client to drive it.

#![allow(dead_code)]

use std::collections::VecDeque;
use std::io::{BufRead, Write};
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::mpsc::{Receiver, RecvTimeoutError, channel};
use std::sync::{Arc, OnceLock};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use serde_json::{Value, json};
use sub_host::Index;
use sub_host::host::{Host, Options, Timers};
use sub_host::ipc::{self, Connection, Listener};
use sub_host::paths::Paths;
use sub_host::serve::{Stop, serve};
use sub_wire::config::{ClientConfig, LocalAgent};

pub const STEP: Duration = Duration::from_secs(10);

/// The mock agent, built once.
pub fn mock_agent() -> PathBuf {
    static AGENT: OnceLock<PathBuf> = OnceLock::new();
    AGENT
        .get_or_init(|| build(&["-p", "sub-mock-agent"]))
        .clone()
}

pub fn build(args: &[&str]) -> PathBuf {
    let output = Command::new(env!("CARGO"))
        .args(["build", "--quiet", "--message-format=json"])
        .args(args)
        .current_dir(env!("CARGO_MANIFEST_DIR"))
        .output()
        .expect("run cargo");
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    String::from_utf8(output.stdout)
        .expect("UTF-8")
        .lines()
        .filter_map(|line| serde_json::from_str::<Value>(line).ok())
        .filter_map(|m| m["executable"].as_str().map(PathBuf::from))
        .next_back()
        .expect("executable")
}

/// A temp folder with a config path, a runtime folder and a workspace. Its
/// paths stay short enough for a socket.
pub struct Fixture {
    pub dir: tempfile::TempDir,
    pub config: PathBuf,
    pub paths: Paths,
    pub ws: String,
}

impl Fixture {
    pub fn new() -> Self {
        // Keep Unix socket names short on macOS. Windows has no /tmp.
        #[cfg(unix)]
        let temp = PathBuf::from("/tmp");
        #[cfg(windows)]
        let temp = std::env::temp_dir();
        let dir = tempfile::Builder::new()
            .prefix("h")
            .tempdir_in(temp)
            .expect("dir");
        #[cfg(unix)]
        let run = dir.path().join("run/sub2agent");
        #[cfg(windows)]
        let run = dir.path().join("sub2agent/run");
        let config = dir.path().join("cfg").join("config.toml");
        std::fs::create_dir_all(config.parent().expect("parent")).expect("cfg");
        let ws = dir.path().join("ws");
        std::fs::create_dir_all(&ws).expect("ws");
        #[cfg(unix)]
        let ws = ws.canonicalize().expect("ws");
        let ws = ws.display().to_string();
        let paths = Paths::in_run_dir(&config, run).expect("paths");
        Self {
            dir,
            config,
            paths,
            ws,
        }
    }

    /// A config whose agent `local:mock` runs the mock agent with
    /// `scenario`, keeping its sessions in this fixture.
    pub fn mock_config(&self, scenario: Value) -> ClientConfig {
        let path = self.dir.path().join("scenario.json");
        let mut scenario = scenario;
        scenario["state_dir"] = json!(self.dir.path().join("mock-state"));
        std::fs::write(&path, scenario.to_string()).expect("scenario");
        let mut cfg = ClientConfig {
            default_agent: "mock".into(),
            ..ClientConfig::default()
        };
        cfg.local.agents.push(LocalAgent {
            id: "mock".into(),
            name: "Mock".into(),
            command: vec![
                mock_agent().display().to_string(),
                "--scenario".into(),
                path.display().to_string(),
            ],
            ..LocalAgent::default()
        });
        cfg
    }

    /// Writes `cfg`-equivalent TOML for binaries that read the config file.
    pub fn write_mock_config(&self, scenario: Value) {
        let cfg = self.mock_config(scenario);
        let command: Vec<String> = cfg.local.agents[0].command.clone();
        let text = format!(
            "default_agent = \"mock\"\n\n[[local.agents]]\nid = \"mock\"\nname = \"Mock\"\ncommand = {}\n",
            serde_json::to_string(&command).expect("json")
        );
        std::fs::write(&self.config, text).expect("config");
    }
}

/// An echo of every prompt: `echo:<prompt>@<cwd>`.
pub fn echo() -> Value {
    json!({ "turns": [{ "match": "", "steps": [{ "text": "echo:{{prompt}}@{{cwd}}" }] }] })
}

pub fn fast() -> Timers {
    Timers {
        stop_grace: Duration::from_secs(2),
        reconnect: Duration::from_millis(1500),
        cancel_grace: Duration::from_millis(500),
        unload: Duration::from_millis(300),
        retry: Duration::from_millis(50),
    }
}

/// A Host serving on its socket in this process.
pub struct Running {
    pub host: Arc<Host>,
    pub stop: Stop,
    thread: Option<JoinHandle<()>>,
}

impl Running {
    pub fn start(paths: &Paths, version: &str, cfg: ClientConfig, timers: Timers) -> Self {
        Self::with_idle(paths, version, cfg, timers, None)
    }

    pub fn with_idle(
        paths: &Paths,
        version: &str,
        cfg: ClientConfig,
        timers: Timers,
        idle: Option<Duration>,
    ) -> Self {
        let listener = ipc::listen(paths).expect("listen");
        Self::on(listener, version, cfg, timers, idle)
    }

    /// Like `start`, with `tune` changing the Host's options.
    pub fn start_with(
        paths: &Paths,
        version: &str,
        cfg: ClientConfig,
        timers: Timers,
        tune: impl FnOnce(&mut Options),
    ) -> Self {
        let listener = ipc::listen(paths).expect("listen");
        Self::serve(listener, version, cfg, timers, None, tune)
    }

    /// Serves on a listener the caller already holds.
    pub fn on(
        listener: Listener,
        version: &str,
        cfg: ClientConfig,
        timers: Timers,
        idle: Option<Duration>,
    ) -> Self {
        Self::serve(listener, version, cfg, timers, idle, |_| {})
    }

    fn serve(
        listener: Listener,
        version: &str,
        cfg: ClientConfig,
        timers: Timers,
        idle: Option<Duration>,
        tune: impl FnOnce(&mut Options),
    ) -> Self {
        let paths = listener.paths().clone();
        let paths = &paths;
        let listener = Arc::new(listener);
        let index = Index::open(&paths.index()).expect("index");
        let mut options = Options::new(version, Arc::new(move || Ok(cfg.clone())), index);
        options.timers = timers;
        options.sources = vec![Arc::new(hermetic())];
        options.log = Arc::new(|line| eprintln!("host: {line}"));
        tune(&mut options);
        let host = Host::new(options);
        let stop = Stop::new();
        let thread = {
            let (host, stop) = (host.clone(), stop.clone());
            thread::spawn(move || {
                serve(&host, &listener, &stop, idle).expect("serve");
            })
        };
        Self {
            host,
            stop,
            thread: Some(thread),
        }
    }

    pub fn finished(&self) -> bool {
        self.thread.as_ref().is_none_or(JoinHandle::is_finished)
    }

    pub fn shut(&mut self) {
        self.stop.stop();
        if let Some(t) = self.thread.take() {
            t.join().expect("serve thread");
        }
    }
}

impl Drop for Running {
    fn drop(&mut self) {
        self.shut();
    }
}

/// Local agents found by absolute path only: whatever the machine has
/// installed (claude, codex) stays out of the tests.
pub fn hermetic() -> sub_host::Local {
    sub_host::Local {
        look: Arc::new(|name: &str| {
            Path::new(name)
                .is_absolute()
                .then(|| sub_host::look::look_path(name))
                .flatten()
        }),
    }
}

pub fn wait_for(what: &str, mut ok: impl FnMut() -> bool) {
    let deadline = Instant::now() + STEP;
    while !ok() {
        assert!(Instant::now() < deadline, "timed out waiting for {what}");
        thread::sleep(Duration::from_millis(20));
    }
}

/// A client connection that speaks ACP lines.
pub struct Client {
    conn: Option<Connection>,
    lines: Receiver<Value>,
    /// Messages read but not yet taken.
    pub seen: VecDeque<Value>,
    next: i64,
}

impl Client {
    pub fn dial(paths: &Paths, version: &str, agent: &str) -> Self {
        Self::from(ipc::connect(paths, version, agent, None).expect("connect"))
    }

    pub fn from(conn: Connection) -> Self {
        let mut reader = conn
            .reader
            .get_ref()
            .try_clone()
            .map(std::io::BufReader::new)
            .expect("clone");
        // What the hello's reader already holds comes first.
        let buffered = conn.reader.buffer().to_vec();
        let (tx, lines) = channel();
        thread::spawn(move || {
            let mut pending = buffered;
            loop {
                while let Some(end) = pending.iter().position(|b| *b == b'\n') {
                    let line: Vec<u8> = pending.drain(..=end).collect();
                    match serde_json::from_slice::<Value>(&line) {
                        Ok(v) => {
                            if tx.send(v).is_err() {
                                return;
                            }
                        }
                        Err(e) => panic!(
                            "bad line from the Host: {e}: {}",
                            String::from_utf8_lossy(&line)
                        ),
                    }
                }
                let chunk = match reader.fill_buf() {
                    Ok([]) | Err(_) => return,
                    Ok(chunk) => chunk.to_vec(),
                };
                reader.consume(chunk.len());
                pending.extend(chunk);
            }
        });
        Self {
            conn: Some(conn),
            lines,
            seen: VecDeque::new(),
            next: 0,
        }
    }

    pub fn send(&self, msg: &Value) {
        let conn = self.conn.as_ref().expect("open");
        let mut line = msg.to_string().into_bytes();
        line.push(b'\n');
        (&conn.socket).write_all(&line).expect("write");
    }

    /// Sends a request; returns its id.
    pub fn call(&mut self, method: &str, params: Value) -> i64 {
        self.next += 1;
        self.send(
            &json!({ "jsonrpc": "2.0", "id": self.next, "method": method, "params": params }),
        );
        self.next
    }

    pub fn notify(&self, method: &str, params: Value) {
        self.send(&json!({ "jsonrpc": "2.0", "method": method, "params": params }));
    }

    pub fn answer(&self, id: &Value, result: Value) {
        self.send(&json!({ "jsonrpc": "2.0", "id": id, "result": result }));
    }

    fn read(&mut self, limit: Duration) -> Option<Value> {
        match self.lines.recv_timeout(limit) {
            Ok(v) => Some(v),
            Err(RecvTimeoutError::Timeout) => None,
            Err(RecvTimeoutError::Disconnected) => None,
        }
    }

    /// The first message, seen or new, that `want` takes.
    pub fn take(&mut self, what: &str, want: impl Fn(&Value) -> bool) -> Value {
        if let Some(i) = self.seen.iter().position(&want) {
            return self.seen.remove(i).expect("seen");
        }
        let deadline = Instant::now() + STEP;
        loop {
            let left = deadline.saturating_duration_since(Instant::now());
            let Some(v) = self.read(left) else {
                panic!("timed out waiting for {what}; seen {:?}", self.seen);
            };
            if want(&v) {
                return v;
            }
            self.seen.push_back(v);
        }
    }

    /// Whether `want` takes a message within `limit`.
    pub fn gets_within(&mut self, limit: Duration, want: impl Fn(&Value) -> bool) -> bool {
        if self.seen.iter().any(&want) {
            return true;
        }
        let deadline = Instant::now() + limit;
        while let Some(v) = self.read(deadline.saturating_duration_since(Instant::now())) {
            let hit = want(&v);
            self.seen.push_back(v);
            if hit {
                return true;
            }
        }
        false
    }

    /// The answer to request `id`: its result or error object.
    pub fn reply(&mut self, id: i64) -> Result<Value, Value> {
        let v = self.take(&format!("reply {id}"), |v| {
            v["id"] == json!(id) && v.get("method").is_none()
        });
        match v.get("error") {
            Some(e) => Err(e.clone()),
            None => Ok(v["result"].clone()),
        }
    }

    pub fn ok(&mut self, method: &str, params: Value) -> Value {
        let id = self.call(method, params);
        self.reply(id).unwrap_or_else(|e| panic!("{method}: {e}"))
    }

    pub fn err(&mut self, method: &str, params: Value) -> Value {
        let id = self.call(method, params);
        match self.reply(id) {
            Ok(r) => panic!("{method} succeeded: {r}"),
            Err(e) => e,
        }
    }

    pub fn init(&mut self, extensions: bool) -> Value {
        let meta = if extensions {
            json!({
                "com.subagent/agents": { "version": 1 },
                "com.subagent/session": { "version": 1 },
                "com.subagent/background": { "version": 1 },
                "com.subagent/stop": { "version": 1 },
                "com.subagent/rename": { "version": 1 },
                "com.subagent/handoff": { "version": 1 },
            })
        } else {
            json!({})
        };
        self.ok(
            "initialize",
            json!({ "protocolVersion": 1, "clientCapabilities": { "_meta": meta } }),
        )
    }

    pub fn new_session(&mut self, ws: &str) -> String {
        let r = self.ok("session/new", json!({ "cwd": ws, "mcpServers": [] }));
        r["sessionId"].as_str().expect("sessionId").to_string()
    }

    pub fn send_prompt(&mut self, session: &str, text: &str) -> i64 {
        self.call("session/prompt", prompt_params(session, text))
    }

    /// Prompts and waits for the answer; returns the stop reason.
    pub fn prompt(&mut self, session: &str, text: &str) -> String {
        let id = self.send_prompt(session, text);
        let r = self.reply(id).unwrap_or_else(|e| panic!("prompt: {e}"));
        r["stopReason"].as_str().unwrap_or_default().to_string()
    }

    /// The agent text seen so far, which it takes.
    pub fn text(&mut self) -> String {
        let mut out = String::new();
        let mut kept = VecDeque::new();
        while let Some(v) = self.seen.pop_front() {
            if v["method"] == "session/update"
                && v["params"]["update"]["sessionUpdate"] == "agent_message_chunk"
            {
                out += v["params"]["update"]["content"]["text"]
                    .as_str()
                    .unwrap_or_default();
            } else {
                kept.push_back(v);
            }
        }
        self.seen = kept;
        out
    }

    /// Waits until the seen messages include `text` as agent text.
    pub fn wait_text(&mut self, text: &str) {
        let mut got = String::new();
        let deadline = Instant::now() + STEP;
        loop {
            got += &self.text();
            if got.contains(text) {
                return;
            }
            let left = deadline.saturating_duration_since(Instant::now());
            match self.read(left) {
                Some(v) => self.seen.push_back(v),
                None => panic!("no agent text {text:?}; got {got:?}"),
            }
        }
    }

    /// Closes the connection, as a terminal that goes away.
    pub fn hang_up(&mut self) {
        if let Some(conn) = self.conn.take() {
            let _ = conn.socket.shutdown(std::net::Shutdown::Both);
        }
    }

    /// Whether the Host closed this connection.
    pub fn closed_by_host(&mut self, limit: Duration) -> bool {
        let deadline = Instant::now() + limit;
        loop {
            match self
                .lines
                .recv_timeout(deadline.saturating_duration_since(Instant::now()))
            {
                Ok(v) => self.seen.push_back(v),
                Err(RecvTimeoutError::Disconnected) => return true,
                Err(RecvTimeoutError::Timeout) => return false,
            }
        }
    }
}

impl Drop for Client {
    fn drop(&mut self) {
        self.hang_up();
    }
}

pub fn prompt_params(session: &str, text: &str) -> Value {
    json!({ "sessionId": session, "prompt": [{ "type": "text", "text": text }] })
}

pub fn is_request(v: &Value, method: &str) -> bool {
    v["method"] == method && v.get("id").is_some()
}

pub fn list_ids(c: &mut Client, ws: &str) -> Vec<String> {
    let r = c.ok("session/list", json!({ "cwd": ws }));
    r["sessions"]
        .as_array()
        .expect("sessions")
        .iter()
        .map(|s| s["sessionId"].as_str().expect("id").to_string())
        .collect()
}

pub fn short_path(p: &Path) -> String {
    p.display().to_string()
}
