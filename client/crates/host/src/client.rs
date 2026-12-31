//! The library API for in-process users such as the TUI: list, start,
//! attach to and leave Host sessions, either through the Local Host's
//! socket or with a Host embedded in this process.
//!
//! ```no_run
//! use sub_host::client::{HostClient, Target};
//!
//! let target = Target::local("/home/me/.config/sub2agent/config.toml".as_ref())?;
//! let mut host = HostClient::open(&target, "")?; // "" = the config's default agent
//! let id = host.new_session("/home/me/project".as_ref(), None)?;
//! host.prompt(&id, "hello")?;
//! while let Some(msg) = host.next(std::time::Duration::from_secs(1)) {
//!     // session/update notifications, session/request_permission requests
//!     # let _ = msg;
//! }
//! host.leave(&id)?; // the session goes on for others, or ends if none is left
//! # Ok::<(), sub_host::client::ClientError>(())
//! ```
//!
//! Everything is plain ACP plus the Host's `_com.subagent/*` extensions,
//! which [`HostClient::open`] opts into; [`HostClient::call`] reaches the
//! rest. A full ACP client may use [`Stream`] instead.

use std::collections::VecDeque;
use std::io::{self, BufRead, Write};
use std::path::{Path, PathBuf};
use std::sync::mpsc::{Receiver, RecvTimeoutError, channel};
use std::sync::{Arc, Mutex, PoisonError};
use std::thread;
use std::time::{Duration, Instant};

use serde_json::{Value, json};

use crate::VERSION;
use crate::host::{
    EXT_AGENTS, EXT_BACKGROUND, EXT_RENAME, EXT_SESSION, EXT_STOP, Host, META_AGENT_ID,
    META_STATUS, METHOD_AGENT_LIST, METHOD_ATTACH, METHOD_DETACH, METHOD_STATUS, METHOD_STOP,
};
use crate::ipc::{self, IpcError};
use crate::paths::Paths;

/// How long a request may wait for its answer.
const CALL_TIMEOUT: Duration = Duration::from_secs(60);

#[derive(Debug, thiserror::Error)]
pub enum ClientError {
    #[error(transparent)]
    Ipc(#[from] IpcError),
    #[error(transparent)]
    Io(#[from] io::Error),
    /// The Host or the agent refused; `data` carries e.g. `{"reason": ...}`.
    #[error("{message} ({code})")]
    Rpc {
        code: i64,
        message: String,
        data: Value,
    },
    #[error("the Host closed the connection")]
    Closed,
    #[error("no answer to {0}")]
    Timeout(String),
    #[error("{0}")]
    State(&'static str),
}

impl ClientError {
    /// The extension error's reason, such as `decisionRequired`.
    pub fn reason(&self) -> Option<&str> {
        match self {
            Self::Rpc { data, .. } => data["reason"].as_str(),
            _ => None,
        }
    }
}

/// Where the Host is.
#[derive(Clone)]
pub enum Target {
    /// The Local Host of a config, reached by its socket. With `exe` set, a
    /// missing Host is started as `<exe> host --auto --config <config>`,
    /// detached, so its sessions outlive this process.
    Local {
        paths: Paths,
        config: PathBuf,
        exe: Option<PathBuf>,
    },
    /// A Host in this process: its sessions end with it. Serve it on its
    /// socket (`serve::serve`) to share it; it must hold the startup lock
    /// so it never writes beside another Host (`ipc::listen`).
    Embedded(Arc<Host>),
}

impl Target {
    /// The Local Host of `config`, started by this executable when none runs.
    pub fn local(config: &Path) -> Result<Self, ClientError> {
        Ok(Self::Local {
            paths: Paths::for_config(config)?,
            config: std::path::absolute(config)?,
            exe: Some(sub_wire::program::own()?),
        })
    }
}

type Sender = Box<dyn FnMut(&[u8]) -> io::Result<()> + Send>;

/// One connection to the Host as newline-delimited JSON-RPC lines.
pub struct Stream {
    lines: Receiver<Vec<u8>>,
    send: Sender,
    close: Option<Box<dyn FnOnce() + Send>>,
}

impl Stream {
    /// Connects with `agent` (such as `local:claude`, or "" for the
    /// default) as the connection's default agent.
    pub fn open(target: &Target, agent: &str) -> Result<Self, ClientError> {
        match target {
            Target::Local { paths, config, exe } => {
                let start = |exe: &Path| -> io::Result<()> {
                    let config = config.to_string_lossy();
                    ipc::start_detached(paths, exe, &["host", "--auto", "--config", &config])
                };
                let start = exe.as_deref().map(|exe| move || start(exe));
                let start = start.as_ref().map(|f| f as &dyn Fn() -> io::Result<()>);
                Ok(Self::socket(ipc::connect_configured(
                    paths, VERSION, agent, start, config,
                )?)?)
            }
            Target::Embedded(host) => Ok(Self::embedded(host, agent)),
        }
    }

    fn socket(conn: ipc::Connection) -> io::Result<Self> {
        let (tx, lines) = channel();
        let mut reader = conn.reader;
        thread::spawn(move || {
            let mut line = Vec::new();
            while matches!(reader.read_until(b'\n', &mut line), Ok(n) if n > 0) {
                if tx.send(std::mem::take(&mut line)).is_err() {
                    return;
                }
            }
        });
        let writer = conn.socket.try_clone()?;
        let socket = conn.socket;
        Ok(Self {
            lines,
            send: Box::new(move |line| (&writer).write_all(line)),
            close: Some(Box::new(move || {
                let _ = socket.shutdown(std::net::Shutdown::Both);
            })),
        })
    }

    fn embedded(host: &Arc<Host>, agent: &str) -> Self {
        let conn = host.connect(agent);
        let (tx, lines) = channel();
        let out = conn.out.clone();
        thread::spawn(move || {
            out.run(|line| tx.send(line.to_vec()).map_err(io::Error::other));
        });
        let (h, id) = (host.clone(), conn.id);
        let pending = Mutex::new(Vec::new());
        let release = host.clone();
        Self {
            lines,
            send: Box::new(move |bytes| {
                // The Host takes whole lines.
                let mut buf = pending.lock().unwrap_or_else(PoisonError::into_inner);
                buf.extend_from_slice(bytes);
                while let Some(end) = buf.iter().position(|b| *b == b'\n') {
                    let line: Vec<u8> = buf.drain(..=end).collect();
                    h.receive(id, &line);
                }
                Ok(())
            }),
            close: Some(Box::new(move || {
                release.release(id);
                conn.out.close();
            })),
        }
    }

    /// Sends one message.
    pub fn send(&mut self, msg: &Value) -> io::Result<()> {
        let mut line = serde_json::to_vec(msg).map_err(io::Error::other)?;
        line.push(b'\n');
        (self.send)(&line)
    }

    /// The next message within `limit`; `Err(Closed)` once the Host is gone.
    pub fn recv(&mut self, limit: Duration) -> Result<Option<Value>, ClientError> {
        loop {
            match self.lines.recv_timeout(limit) {
                Ok(line) => match serde_json::from_slice(&line) {
                    Ok(v) => return Ok(Some(v)),
                    Err(_) => continue, // never from our Host; skip, do not guess
                },
                Err(RecvTimeoutError::Timeout) => return Ok(None),
                Err(RecvTimeoutError::Disconnected) => return Err(ClientError::Closed),
            }
        }
    }
}

impl Drop for Stream {
    fn drop(&mut self) {
        if let Some(close) = self.close.take() {
            close();
        }
    }
}

/// A blocking client of the Host: requests wait for their answer; other
/// messages queue for [`HostClient::next`].
pub struct HostClient {
    stream: Stream,
    next_id: i64,
    inbox: VecDeque<Value>,
    can_stop: bool,
}

impl HostClient {
    /// Connects and initializes, opting into the Host's extensions.
    pub fn open(target: &Target, agent: &str) -> Result<Self, ClientError> {
        let mut client = Self {
            stream: Stream::open(target, agent)?,
            next_id: 0,
            inbox: VecDeque::new(),
            can_stop: false,
        };
        let v1 = json!({ "version": 1 });
        let meta = json!({ EXT_AGENTS: v1, EXT_SESSION: v1, EXT_BACKGROUND: v1, EXT_STOP: v1, EXT_RENAME: v1 });
        let init = client.call(
            "initialize",
            json!({
                "protocolVersion": 1,
                "clientCapabilities": { "_meta": meta },
                "clientInfo": { "name": "sub", "version": VERSION },
            }),
        )?;
        let meta = &init["agentCapabilities"]["_meta"];
        client.can_stop = meta[EXT_SESSION]["version"] == 1 && meta[EXT_STOP]["version"] == 1;
        Ok(client)
    }

    /// Sends a request and waits for its answer.
    pub fn call(&mut self, method: &str, params: Value) -> Result<Value, ClientError> {
        self.next_id += 1;
        let id = self.next_id;
        let msg = json!({ "jsonrpc": "2.0", "id": id, "method": method, "params": params });
        self.stream.send(&msg)?;
        let deadline = Instant::now() + CALL_TIMEOUT;
        loop {
            let left = deadline.saturating_duration_since(Instant::now());
            let Some(v) = self.stream.recv(left)? else {
                return Err(ClientError::Timeout(method.into()));
            };
            if v["id"] == json!(id) && v.get("method").is_none() {
                return match v.get("error") {
                    None => Ok(v["result"].clone()),
                    Some(e) => Err(ClientError::Rpc {
                        code: e["code"].as_i64().unwrap_or_default(),
                        message: e["message"].as_str().unwrap_or_default().into(),
                        data: e["data"].clone(),
                    }),
                };
            }
            self.inbox.push_back(v);
        }
    }

    /// Answers a request from the Host, such as a permission ask.
    pub fn answer(&mut self, id: &Value, result: Value) -> io::Result<()> {
        self.stream
            .send(&json!({ "jsonrpc": "2.0", "id": id, "result": result }))
    }

    /// The next notification or request, waiting up to `limit`.
    pub fn next(&mut self, limit: Duration) -> Option<Value> {
        if let Some(v) = self.inbox.pop_front() {
            return Some(v);
        }
        self.stream.recv(limit).ok().flatten()
    }

    /// The agents the Host offers in `cwd`, with their availability.
    pub fn agents(&mut self, cwd: &Path) -> Result<Vec<Value>, ClientError> {
        let r = self.call(METHOD_AGENT_LIST, json!({ "cwd": cwd }))?;
        Ok(r["agents"].as_array().cloned().unwrap_or_default())
    }

    /// The sessions of workspace `cwd` (all of them with `None`).
    pub fn list(&mut self, cwd: Option<&Path>) -> Result<Vec<Value>, ClientError> {
        let mut all = Vec::new();
        let mut cursor = Value::Null;
        loop {
            let mut params = json!({ "cwd": cwd });
            if !cursor.is_null() {
                params["cursor"] = cursor;
            }
            let r = self.call("session/list", params)?;
            all.extend(r["sessions"].as_array().cloned().unwrap_or_default());
            cursor = r["nextCursor"].clone();
            if cursor.is_null() {
                return Ok(all);
            }
        }
    }

    /// Starts a session in `cwd` with `agent`, or the connection's default.
    pub fn new_session(&mut self, cwd: &Path, agent: Option<&str>) -> Result<String, ClientError> {
        let mut params = json!({ "cwd": cwd, "mcpServers": [] });
        if let Some(agent) = agent {
            params["_meta"] = json!({ META_AGENT_ID: agent });
        }
        let r = self.call("session/new", params)?;
        Ok(r["sessionId"].as_str().unwrap_or_default().into())
    }

    /// Attaches to a session, live or not; its history arrives as
    /// `session/update`s before this returns, and open asks after.
    pub fn attach(&mut self, id: &str, cwd: &Path) -> Result<Value, ClientError> {
        self.call(
            "session/load",
            json!({ "sessionId": id, "cwd": cwd, "mcpServers": [] }),
        )
    }

    /// Sends a prompt; its answer (`{"stopReason": ...}`) comes through
    /// [`HostClient::next`] as a response.
    pub fn prompt(&mut self, id: &str, text: &str) -> io::Result<()> {
        self.next_id += 1;
        let params = json!({ "sessionId": id, "prompt": [{ "type": "text", "text": text }] });
        let msg = json!({ "jsonrpc": "2.0", "id": self.next_id, "method": "session/prompt", "params": params });
        self.stream.send(&msg)
    }

    /// The session's status: runtime, activity, attachments, generation...
    pub fn status(&mut self, id: &str) -> Result<Value, ClientError> {
        self.call(METHOD_STATUS, json!({ "sessionId": id }))
    }

    /// Stop exactly one live turn from a short-lived control connection.
    /// Never use session/load here: a stop must not launch a new runtime.
    /// Dropping this client releases the temporary attachment without
    /// responding to any permissions or forms in its inbox.
    pub fn stop_turn(mut self, cwd: &Path, id: &str) -> Result<u64, ClientError> {
        use ClientError::State;
        if !self.can_stop {
            return Err(State("This Local Host cannot stop an individual task"));
        }
        let row = self
            .list(Some(cwd))?
            .into_iter()
            .find(|row| row["sessionId"] == id && row["cwd"].as_str() == cwd.to_str())
            .ok_or(State("No matching session ID in this folder"))?;
        let generation = row["_meta"][META_STATUS]["generation"]
            .as_str()
            .filter(|value| !value.is_empty())
            .ok_or(State("That session is not live"))?;
        let before = self.status(id)?;
        if before["generation"] != generation || before["runtime"] != "live" {
            return Err(State("The session changed. Check sub sessions"));
        }
        let task = before["activeTaskId"]
            .as_str()
            .filter(|value| !value.is_empty())
            .ok_or(State("That session has no active turn"))?;
        let joined = self.call(
            METHOD_ATTACH,
            json!({"sessionId": id, "generation": generation}),
        )?;
        if joined["generation"] != generation || joined["activeTaskId"] != task {
            return Err(State("The active turn changed. Check sub sessions"));
        }
        let answer = self.call(
            METHOD_STOP,
            json!({
                "sessionId": id, "generation": generation, "taskId": task,
                "operationId": crate::host::random_id("stop-"),
            }),
        )?;
        let unknown = State("Stop unconfirmed. Check sub sessions before retrying");
        if answer["taskId"] != task || answer["disposition"] != "stopping" {
            return Err(unknown);
        }
        answer["discarded"].as_u64().ok_or(unknown)
    }

    /// Leaves a session: it goes on for the other terminals, or ends when
    /// this was the last one.
    pub fn leave(&mut self, id: &str) -> Result<(), ClientError> {
        self.call("session/close", json!({ "sessionId": id }))
            .map(drop)
    }

    /// Leaves a session but keeps it loaded for a while; refused with
    /// reason `decisionRequired` while unattended work would be left.
    pub fn detach(&mut self, id: &str) -> Result<Value, ClientError> {
        let status = self.status(id)?;
        let op = crate::host::random_id("detach-");
        self.call(
            METHOD_DETACH,
            json!({ "sessionId": id, "generation": status["generation"], "operationId": op }),
        )
    }
}
