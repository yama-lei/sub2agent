//! The Local Host (spec §13): terminates ACP for every local client, starts
//! one agent per live session and keeps the session index. Sessions can be
//! shared by several clients (spec §13.4).
//!
//! All state sits behind one lock and changes in short steps; nothing under
//! the lock waits for a peer, since every peer has an outbox.

use std::collections::{BTreeMap, BTreeSet, HashMap, VecDeque};
use std::panic::AssertUnwindSafe;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Condvar, Mutex, MutexGuard, PoisonError, Weak};
use std::time::{Duration, Instant};

use chrono::Utc;
use serde::Deserialize;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use sub_wire::acp::{
    CONNECTION, DisplayCaps, LOST_AGENT, LOST_CONNECTION, LOST_UNSENT, META_LEAVING,
    META_NOT_CONNECTED,
};
use sub_wire::config::ClientConfig;

use crate::agents::{Agent, PromptCaps};
use crate::display::{self, Update};
use crate::handoff;
use crate::index::{Index, SessionRecord};
use crate::jsonrpc::{
    AUTH_REQUIRED, CANCELLED, INTERNAL, INVALID_PARAMS, INVALID_REQUEST, METHOD_NOT_FOUND, Msg,
    NOT_FOUND, Object, PARSE_ERROR, Raw, RpcError, decode, id_key, null, raw,
};
use crate::native::{self, Found, NativeHomes};
use crate::outbox::Outbox;
use crate::runtime::{Event, Link, Log};
use crate::source::{Local, Source};
use crate::workspace::workspace;

mod recovery;
use recovery::{Down, Loss, Tools};

/// Extension keys and methods (spec §13.6).
pub const EXT_AGENTS: &str = "com.subagent/agents";
pub const EXT_SESSION: &str = "com.subagent/session";
pub const EXT_BACKGROUND: &str = "com.subagent/background";
pub const EXT_STOP: &str = "com.subagent/stop";
pub const EXT_RENAME: &str = "com.subagent/rename";
pub const EXT_HANDOFF: &str = "com.subagent/handoff";
pub const EXT_PRINT: &str = "com.subagent/print";
pub const METHOD_AGENT_LIST: &str = "_com.subagent/agents/list";
pub const METHOD_STATUS: &str = "_com.subagent/session/status";
pub const METHOD_ATTACH: &str = "_com.subagent/session/attach";
pub const METHOD_DETACH: &str = "_com.subagent/session/detach";
pub const METHOD_BACKGROUND: &str = "_com.subagent/session/background";
pub const METHOD_STOP: &str = "_com.subagent/session/stop";
pub const METHOD_RENAME: &str = "_com.subagent/session/rename";
/// Writes earlier conversations as text for the agent that takes over.
pub const METHOD_HANDOFF: &str = "_com.subagent/session/handoff";
/// Sent to clients with the session extension when a status changes.
pub const METHOD_STATUS_CHANGED: &str = "_com.subagent/session/status_changed";
pub const META_AGENT_ID: &str = "com.subagent/agentId";
/// Display snapshot in session/list. Mutations still require live task ids.
pub const META_STATUS: &str = "com.subagent/status";
/// A prompt's retry key; it comes with `com.subagent/generation`.
pub const META_OPERATION_ID: &str = "com.subagent/operationId";
pub const META_GENERATION: &str = "com.subagent/generation";
/// Marks the echo of a client's own prompt.
pub const META_TASK_ID: &str = "com.subagent/taskId";
/// In a list: made by the agent's own program and never opened here.
pub const META_NATIVE: &str = "com.subagent/native";
/// In a list: another program may have it open.
pub const META_OPEN_ELSEWHERE: &str = "com.subagent/openElsewhere";
const META_PREFIX: &str = "com.subagent/";

const LIST_PAGE: usize = 50;
/// Prompts that may wait behind a running one.
const MAX_QUEUED: usize = 32;
/// Recorded operations per session (the retry window).
const MAX_OPS: usize = 64;

/// How long things may take. Tests shorten them.
#[derive(Debug, Clone, Copy)]
pub struct Timers {
    /// A stopped agent's time to exit before its group is killed.
    pub stop_grace: Duration,
    /// How long work goes on after the last client vanished unannounced.
    pub reconnect: Duration,
    /// How long an agent may ignore a cancel before it is stopped.
    pub cancel_grace: Duration,
    /// How long an idle session without a client keeps its agent.
    pub unload: Duration,
    /// The first wait between two attempts to reach a lost server.
    pub retry: Duration,
}

impl Default for Timers {
    fn default() -> Self {
        Self {
            stop_grace: Duration::from_secs(3),
            reconnect: Duration::from_secs(15),
            cancel_grace: Duration::from_secs(5),
            unload: Duration::from_secs(60),
            retry: Duration::from_secs(1),
        }
    }
}

pub type LoadConfig = Arc<dyn Fn() -> Result<ClientConfig, String> + Send + Sync>;

pub struct Options {
    pub version: String,
    /// Read again for every new session, so edits apply without a restart.
    pub load_config: LoadConfig,
    pub index: Index,
    /// One line, without its end.
    pub log: Log,
    pub sources: Vec<Arc<dyn Source>>,
    pub timers: Timers,
    /// What may wait for one client before it is cut off; a session keeps
    /// a quarter of it for clients that join later. Tests shorten it.
    pub outbox_limit: usize,
    /// Where to look for the conversations of the agents' own programs.
    /// `None` lists none.
    pub native: Option<NativeHomes>,
    /// Where the history for a handoff is written. `None` offers none.
    pub handoff: Option<PathBuf>,
}

impl Options {
    /// A Host with the local agents, logging nowhere.
    pub fn new(version: &str, load_config: LoadConfig, index: Index) -> Self {
        Self {
            version: version.into(),
            load_config,
            index,
            log: Arc::new(|_| {}),
            sources: vec![Arc::new(Local::new())],
            timers: Timers::default(),
            outbox_limit: crate::outbox::DEFAULT_LIMIT,
            native: None,
            handoff: None,
        }
    }
}

pub struct Host {
    state: Mutex<State>,
    /// Wakes the timer thread and those that wait for the Host to idle.
    changed: Condvar,
}

/// One client connection as seen from outside: messages for it arrive in
/// `out`, one line each.
pub struct ConnHandle {
    pub id: u64,
    pub out: Arc<Outbox>,
}

struct State {
    me: Weak<Host>,
    version: String,
    load_config: LoadConfig,
    index: Index,
    log: Log,
    sources: Vec<Arc<dyn Source>>,
    timers: Timers,
    outbox_limit: usize,
    native: Option<NativeHomes>,
    handoff: Option<PathBuf>,
    conns: HashMap<u64, Conn>,
    live: HashMap<String, Session>,
    /// Running and stopping agents until each has been reaped.
    processes: BTreeSet<String>,
    next: u64,
    idle_since: Option<Instant>,
    stopped: bool,
}

#[derive(Default)]
struct OptIn {
    agents: bool,
    session: bool,
    background: bool,
    stop: bool,
    rename: bool,
    handoff: bool,
    print: bool,
}

struct Conn {
    out: Arc<Outbox>,
    default_agent: String,
    cloud_scope: Option<String>,
    initialized: bool,
    display: DisplayCaps,
    opt_in: OptIn,
    sessions: BTreeSet<String>,
    /// Our request id key → the session and ask it stands for.
    asks: HashMap<String, (String, u64)>,
    next_ask: u64,
}

/// One live session: a generation of an indexed session. It may go through
/// several agent processes.
struct Session {
    rec: SessionRecord,
    /// The v1 index has a title but no provenance. Keep any existing name
    /// on load, and any explicit rename over the harness's auto-titling.
    keep_title: bool,
    generation: String,
    agent: Agent,
    link: Box<dyn Link>,
    /// The current process; events of any other are ignored.
    process: String,
    ready: bool,
    /// The agent is gone and the session waits to be resumed.
    down: Option<Down>,
    /// The cloud agent runs on, but the connection to it is gone.
    offline: bool,
    /// The server has no free account for it yet.
    queued: bool,
    /// The session its client leaves for it.
    leaving: Option<String>,
    /// The cloud session, for the next one to replace.
    server_session: String,
    /// The agent can open earlier conversations, as far as known.
    loads: bool,
    /// What the agent must hear about an interrupted turn before the next.
    note: Option<String>,
    /// From the client that opened the session, for a restart.
    mcp_servers: Raw,
    meta: Object,
    /// What the opening editor negotiated for this generation.
    display: DisplayCaps,
    /// What the agent answered to new or load, without the session id,
    /// kept current; a client that joins gets it.
    setup: Object,
    clients: BTreeSet<u64>,
    next_call: u64,
    calls: HashMap<String, Call>,
    task: Option<Task>,
    queue: VecDeque<Prompt>,
    asks: BTreeMap<u64, Ask>,
    next_ask: u64,
    journal: Journal,
    /// The task that may go on without a client.
    background: Option<String>,
    ops: VecDeque<Op>,
    due: Option<(Instant, Due)>,
    /// The status last announced.
    announced: String,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Due {
    /// The last client vanished: work goes on for a while.
    Reconnect,
    /// The current task was cancelled: the agent may wind down.
    Cancelled,
    /// Nothing is left to do: the agent may go.
    Unload,
}

/// A request the Host made of an agent, waiting for the answer.
enum Call {
    Initialize(Start),
    New(Start),
    /// A new harness session for one that never ran.
    Fresh(Start),
    Load(Start),
    Prompt(String),
    Forward {
        conn: u64,
        id: Raw,
        method: String,
        params: Raw,
    },
    /// Puts a setting back after a restart.
    Restore {
        method: String,
        params: Raw,
    },
}

struct Start {
    /// Who asked for the session; none when the Host resumes it.
    client: Option<(u64, Raw)>,
    load: bool,
}

struct Prompt {
    from: u64,
    waiters: Vec<(u64, Raw)>,
    params: Raw,
    op: Option<String>,
    /// The clients saw it already.
    shown: bool,
}

struct Task {
    id: String,
    from: u64,
    /// As the client sent them, should the prompt turn out unsent.
    params: Raw,
    /// The note it carried.
    note: Option<String>,
    tools: Tools,
    /// Only the originating script is eligible to refuse a scripted ask.
    script: Option<u64>,
    /// The Host already fanned these blocks out. Some harnesses echo the
    /// same blocks again. Keep fingerprints, not a second file or image.
    echoes: VecDeque<[u8; 32]>,
    /// Who gets the answer: the sender, and those who retried it.
    waiters: Vec<(u64, Raw)>,
    op: Option<String>,
}

/// An agent request put to every attached client; the first valid answer
/// is the one.
struct Ask {
    agent_id: Raw,
    method: String,
    params: Raw,
    /// For a permission: the options the answer must pick from.
    options: Option<BTreeSet<String>>,
    /// The id each client got.
    sent: BTreeMap<u64, Raw>,
    failed: Option<RpcError>,
}

/// One session in a list.
struct Row {
    rec: SessionRecord,
    native: bool,
    elsewhere: bool,
}

/// A recorded operation, so that a retry gets the outcome and never acts
/// twice.
struct Op {
    id: String,
    digest: [u8; 32],
    outcome: Option<Result<Raw, RpcError>>,
}

/// Updates kept for clients that join later. A joiner gets them all at
/// once, so they must fit well within its outbox.
struct Journal {
    lines: VecDeque<Update>,
    bytes: usize,
    max: usize,
    truncated: bool,
}

impl Journal {
    fn new(outbox_limit: usize) -> Self {
        Self {
            lines: VecDeque::new(),
            bytes: 0,
            max: outbox_limit / 4,
            truncated: false,
        }
    }

    fn push(&mut self, line: Update) {
        if !line.replayable() {
            return;
        }
        self.bytes += line.size();
        self.lines.push_back(line);
        while self.bytes > self.max {
            let Some(old) = self.lines.pop_front() else {
                break;
            };
            self.bytes -= old.size();
            self.truncated = true;
        }
    }
}

#[derive(Deserialize, Default)]
#[serde(default, rename_all = "camelCase")]
struct Params {
    session_id: Option<String>,
    cwd: Option<String>,
    mcp_servers: Option<Raw>,
    cursor: Option<String>,
    generation: Option<String>,
    task_id: Option<String>,
    operation_id: Option<String>,
    queued: Option<String>,
    #[serde(rename = "_meta")]
    meta: Option<Object>,
}

impl Params {
    fn session(&self) -> &str {
        self.session_id.as_deref().unwrap_or_default()
    }

    fn meta_text(&self, key: &str) -> Option<String> {
        decode(self.meta.as_ref()?.get(key).map(|v| &**v))
    }
}

fn lock<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    m.lock().unwrap_or_else(PoisonError::into_inner)
}

pub(crate) fn random_id(prefix: &str) -> String {
    let mut bytes = [0u8; 12];
    // Without randomness ids could repeat across Hosts: count instead and
    // keep them apart by time, which is still unique within this index.
    if getrandom::fill(&mut bytes).is_err() {
        let nanos = Utc::now().timestamp_nanos_opt().unwrap_or_default();
        bytes[..8].copy_from_slice(&nanos.to_le_bytes());
    }
    let hex: String = bytes.iter().map(|b| format!("{b:02x}")).collect();
    format!("{prefix}{hex}")
}

/// Host-private metadata never reaches an agent.
fn strip_meta(meta: &Object) -> Object {
    meta.iter()
        .filter(|(k, _)| !k.starts_with(META_PREFIX))
        .map(|(k, v)| (k.clone(), v.clone()))
        .collect()
}

/// Puts `session` into params.sessionId, if there is one, and drops
/// Host-private `_meta`.
fn rewrite_params(params: Option<&Raw>, session: &str) -> Raw {
    let Some(mut object) = decode::<Object>(params.map(|p| &**p)) else {
        return params.cloned().unwrap_or_else(null);
    };
    if object.contains_key("sessionId") {
        object.insert("sessionId".into(), raw(&session));
    }
    if let Some(meta) = decode::<Object>(object.get("_meta").map(|v| &**v)) {
        let meta = strip_meta(&meta);
        if meta.is_empty() {
            object.remove("_meta");
        } else {
            object.insert("_meta".into(), raw(&meta));
        }
    }
    raw(&object)
}

fn mcp_or_empty(raw_servers: Option<&Raw>) -> Raw {
    match raw_servers {
        Some(v) if v.get() != "null" => v.clone(),
        _ => raw(&json!([])),
    }
}

/// Only context written by the client is omitted. A user can still type
/// or paste a preamble as part of their own message.
fn context_note(block: &Value) -> bool {
    block["type"] == "text"
        && block["annotations"]["audience"]
            .as_array()
            .is_some_and(|a| a.len() == 1 && a[0] == "assistant")
        && block["text"].as_str().is_some_and(|s| {
            s.starts_with(sub_wire::acp::HANDOFF_INTRO)
                || s.starts_with(sub_wire::acp::INTERRUPTED_INTRO)
        })
}

/// The first line of a prompt's text, at most 80 characters.
fn prompt_title(params: &Raw) -> String {
    let p: Value = decode(Some(params)).unwrap_or_default();
    let blocks = p.get("prompt").and_then(Value::as_array);
    for block in blocks.into_iter().flatten() {
        if block.get("type").and_then(Value::as_str) != Some("text") {
            continue;
        }
        let text = block.get("text").and_then(Value::as_str).unwrap_or("");
        let line = text.trim().lines().next().unwrap_or("");
        // Approval output and handoff notes are separate context blocks.
        // Never use a pasted key as a session label on disk or at exit.
        if sub_wire::privacy::likely_secret(line)
            || context_note(block)
            || line.starts_with("I ran this command myself in ")
        {
            continue;
        }
        let title: String = if line.chars().count() > 80 {
            line.chars().take(79).chain(['…']).collect()
        } else {
            line.into()
        };
        if !title.is_empty() {
            return title;
        }
    }
    String::new()
}

/// A title is copied to terminal UIs. Reject controls before trimming,
/// including when they only occur at the beginning or end of the name.
fn validated_title(value: &Value) -> Result<&str, RpcError> {
    let name = value.as_str().unwrap_or_default();
    let invalid = name.chars().any(|c| {
        c.is_control()
            || matches!(c,
                '\u{2028}'..='\u{202e}' | '\u{2066}'..='\u{2069}' |
                '\u{061c}' | '\u{200e}' | '\u{200f}'
            )
    });
    let title = name.trim();
    if invalid || title.is_empty() || title.chars().count() > 128 {
        return Err(RpcError::new(
            INVALID_PARAMS,
            "use a single-line title of 1 to 128 characters without control characters",
        ));
    }
    Ok(title)
}

fn block_digest(block: &Value) -> [u8; 32] {
    // Some harnesses echo a text block without its display annotations.
    let plain;
    let block = if context_note(block) {
        plain = json!({"type":"text", "text":block["text"]});
        &plain
    } else {
        block
    };
    let mut hash = Sha256::new();
    // Both serde_json::Value and writing into a Vec are infallible.
    let mut bytes = Vec::new();
    let _ = serde_json::to_writer(&mut bytes, block);
    hash.update(&bytes);
    hash.finalize().into()
}

/// The identity of a request's input, for retries.
fn digest(method: &str, params: Option<&Raw>) -> [u8; 32] {
    let object: Object = decode(params.map(|p| &**p)).unwrap_or_default();
    let mut hash = Sha256::new();
    hash.update(method.as_bytes());
    hash.update([0]);
    hash.update(crate::jsonrpc::encode(&object));
    hash.finalize().into()
}

fn ext_error(reason: &str, message: impl Into<String>) -> RpcError {
    RpcError::extension(reason, message)
}

fn cancelled_outcome() -> Raw {
    raw(&json!({ "outcome": { "outcome": "cancelled" } }))
}

impl Host {
    pub fn new(opts: Options) -> Arc<Self> {
        let host = Arc::new_cyclic(|me| Host {
            state: Mutex::new(State {
                me: me.clone(),
                version: opts.version,
                load_config: opts.load_config,
                index: opts.index,
                log: opts.log,
                sources: opts.sources,
                timers: opts.timers,
                outbox_limit: opts.outbox_limit,
                native: opts.native,
                handoff: opts.handoff,
                conns: HashMap::new(),
                live: HashMap::new(),
                processes: BTreeSet::new(),
                next: 0,
                idle_since: Some(Instant::now()),
                stopped: false,
            }),
            changed: Condvar::new(),
        });
        let weak = Arc::downgrade(&host);
        let _ = std::thread::Builder::new()
            .name("host-timers".into())
            .spawn(move || run_timers(&weak));
        host
    }

    fn with<T>(&self, f: impl FnOnce(&mut State) -> T) -> T {
        let out = f(&mut lock(&self.state));
        self.changed.notify_all();
        out
    }

    pub fn version(&self) -> String {
        lock(&self.state).version.clone()
    }

    /// Registers a client connection whose new sessions use `default_agent`
    /// (empty: the config's default).
    pub fn connect(&self, default_agent: &str) -> ConnHandle {
        let scope = self.with(|s| s.config().ok().as_ref().and_then(crate::cloud::scope));
        self.connect_scoped(default_agent, scope)
    }

    pub(crate) fn connect_scoped(
        &self,
        default_agent: &str,
        cloud_scope: Option<String>,
    ) -> ConnHandle {
        self.with(|s| {
            s.next += 1;
            let out = Arc::new(Outbox::new(s.outbox_limit));
            if s.stopped {
                out.close();
                return ConnHandle { id: s.next, out };
            }
            let conn = Conn {
                out: out.clone(),
                default_agent: default_agent.into(),
                cloud_scope,
                initialized: false,
                display: DisplayCaps::default(),
                opt_in: OptIn::default(),
                sessions: BTreeSet::new(),
                asks: HashMap::new(),
                next_ask: 0,
            };
            s.conns.insert(s.next, conn);
            s.touch();
            ConnHandle { id: s.next, out }
        })
    }

    /// Handles one line from a client.
    pub fn receive(&self, conn: u64, line: &[u8]) {
        let msg = Msg::parse(line);
        self.with(|s| {
            if !s.conns.contains_key(&conn) {
                return;
            }
            match msg {
                Err(why) => {
                    let error = RpcError::new(PARSE_ERROR, format!("parse error: {why}"));
                    s.send(conn, &Msg::answer(null(), Err(error)));
                }
                Ok(msg) if msg.method.is_empty() => s.answer(conn, msg),
                Ok(msg) if msg.id.is_some() => s.request(conn, msg),
                Ok(msg) => s.notification(conn, msg),
            }
        });
    }

    /// Ends a client connection. Its sessions go on for the reconnect
    /// grace, or as long as other clients stay.
    pub fn release(&self, conn: u64) {
        self.with(|s| s.release(conn));
    }

    /// Writes one line to the Host's log.
    pub fn log(&self, line: &str) {
        let log = lock(&self.state).log.clone();
        log(line);
    }

    /// Live sessions.
    pub fn live_count(&self) -> usize {
        lock(&self.state).live.len()
    }

    /// Live sessions that a client uses or that are working.
    pub fn busy_count(&self) -> usize {
        let s = lock(&self.state);
        s.live.values().filter(|x| x.busy()).count()
    }

    pub fn has_clients(&self) -> bool {
        !lock(&self.state).conns.is_empty()
    }

    /// How long the Host has had no client and no busy session.
    pub fn idle_for(&self) -> Duration {
        lock(&self.state)
            .idle_since
            .map(|t| t.elapsed())
            .unwrap_or_default()
    }

    /// Waits until the Host has been idle for `limit`, or `stop` says so.
    /// Returns whether it went idle.
    pub fn wait_idle(&self, limit: Duration, stop: impl Fn() -> bool) -> bool {
        let mut s = lock(&self.state);
        loop {
            if stop() || s.stopped {
                return false;
            }
            let idle = s.idle_since.map(|t| t.elapsed());
            if idle.is_some_and(|d| d >= limit) {
                return true;
            }
            let wait = idle
                .map_or(limit, |d| limit - d)
                .min(Duration::from_millis(250));
            s = self
                .changed
                .wait_timeout(s, wait)
                .map(|(s, _)| s)
                .unwrap_or_else(|e| e.into_inner().0);
        }
    }

    /// Ends every session and client.
    pub fn shutdown(&self) {
        let _ = self.shutdown_and_wait();
    }

    /// Only acknowledge a clean stop when every generation reported exit.
    pub(crate) fn shutdown_and_wait(&self) -> Result<(), &'static str> {
        self.with(|s| {
            s.stopped = true;
            let ids: Vec<_> = s.live.keys().cloned().collect();
            for id in ids {
                s.end(&id, "Host stopped");
            }
            for conn in s.conns.values() {
                conn.out.close();
            }
            s.conns.clear();
        });
        // Stop is asynchronous so no agent can block the state lock. Keep
        // the Host process around while those workers finish, including
        // sessions explicitly closed just before shutdown. The bridge and
        // the child each have one grace, plus time to reap a killed child.
        let state = lock(&self.state);
        let limit = state.timers.stop_grace * 2 + Duration::from_secs(1);
        let (state, _) = self
            .changed
            .wait_timeout_while(state, limit, |s| !s.processes.is_empty())
            .unwrap_or_else(PoisonError::into_inner);
        if !state.processes.is_empty() {
            let why = "Host: timed out waiting for agent cleanup";
            state.logf(why);
            return Err(why);
        }
        Ok(())
    }

    fn agent_event(&self, session: &str, process: &str, event: Event) {
        self.with(|s| {
            if matches!(event, Event::Exited(_)) {
                s.processes.remove(process);
            }
            let current = s.live.get(session).is_some_and(|x| x.process == process);
            if !current {
                return;
            }
            match event {
                Event::Message(msg) => s.agent_message(session, msg),
                Event::Bad(why) => {
                    let agent = s
                        .live
                        .get(session)
                        .map(|x| x.agent.id.clone())
                        .unwrap_or_default();
                    s.logf(&format!(
                        "session {session}: {agent} sent a bad message: {why}"
                    ));
                }
                Event::Exited(why) => {
                    let agent = s
                        .live
                        .get(session)
                        .map(|x| x.agent.id.clone())
                        .unwrap_or_default();
                    match &why {
                        Some(why) => s.logf(&format!("session {session}: {agent} exited: {why}")),
                        None => s.logf(&format!("session {session}: {agent} exited")),
                    }
                    s.lost(session, &Loss::Exited(why));
                }
            }
        });
    }
}

/// Runs the session timers until the Host is gone or stopped.
fn run_timers(host: &Weak<Host>) {
    loop {
        let Some(host) = host.upgrade() else {
            return;
        };
        let mut s = lock(&host.state);
        if s.stopped {
            return;
        }
        let now = Instant::now();
        let due: Vec<_> = s
            .live
            .iter()
            .filter_map(|(id, x)| {
                x.due
                    .filter(|(t, _)| *t <= now)
                    .map(|(_, d)| (id.clone(), d))
            })
            .collect();
        for (id, due) in due {
            s.expire(&id, due);
        }
        let retry: Vec<_> = s
            .live
            .iter()
            .filter(|(_, x)| x.retry().is_some_and(|t| t <= now))
            .map(|(id, _)| id.clone())
            .collect();
        for id in retry {
            s.recover(&id);
            s.settle(&id);
        }
        let next = s
            .live
            .values()
            .flat_map(|x| [x.due.map(|(t, _)| t), x.retry()])
            .flatten()
            .min();
        let wait = next.map_or(Duration::from_secs(1), |t| t.saturating_duration_since(now));
        let s = host
            .changed
            .wait_timeout(s, wait.min(Duration::from_secs(1)))
            .map(|(s, _)| s)
            .unwrap_or_else(|e| e.into_inner().0);
        drop(s);
    }
}

impl Session {
    fn retry(&self) -> Option<Instant> {
        self.down.as_ref().and_then(|d| d.retry)
    }

    /// The agent has yet to open the session for the first time.
    fn opening(&self) -> bool {
        !self.ready && self.down.is_none()
    }

    fn accepts_print(&self) -> bool {
        self.ready && self.task.is_none() && self.asks.is_empty() && self.queue.is_empty()
    }

    fn busy(&self) -> bool {
        !self.clients.is_empty()
            || self.opening()
            || self.task.is_some()
            || self.background.is_some()
    }

    /// The latest title is sent separately on attach so even a truncated
    /// journal ends with the user's choice, never an old generated name.
    fn title_update(&self) -> Msg {
        Msg::notification(
            "session/update",
            raw(&json!({
                "sessionId": self.rec.id,
                "update": { "sessionUpdate": "session_info_update", "title": self.rec.title },
            })),
        )
    }

    fn stopping(&self) -> bool {
        matches!(self.due, Some((_, Due::Cancelled)))
    }

    /// Complete a pending operation or record an immediate result. Only
    /// completed operations age out, in completion order. A long-running
    /// turn must survive any number of joins and detaches.
    fn remember(&mut self, id: &str, digest: [u8; 32], outcome: Result<Raw, RpcError>) {
        if self.ops.iter().filter(|o| o.outcome.is_some()).count() >= MAX_OPS
            && let Some(old) = self.ops.iter().position(|o| o.outcome.is_some())
        {
            self.ops.remove(old);
        }
        self.ops.push_back(Op {
            id: id.into(),
            digest,
            outcome: Some(outcome),
        });
    }

    fn complete(&mut self, op: Option<&str>, outcome: &Result<Raw, RpcError>) {
        if let Some(op) = op
            && let Some(index) = self.ops.iter().position(|o| o.id == op)
            && let Some(pending) = self.ops.remove(index)
        {
            self.remember(op, pending.digest, outcome.clone());
        }
    }

    fn call(&mut self, method: &str, params: Raw, call: Call) {
        self.next_call += 1;
        let id = raw(&self.next_call);
        self.calls.insert(id_key(&id), call);
        self.link.send(&Msg::request(id, method, params));
    }

    fn notify(&self, method: &str, params: Raw) {
        self.link.send(&Msg::notification(method, params));
    }

    fn to_agent(&self, id: Raw, outcome: Result<Raw, RpcError>) {
        self.link.send(&Msg::answer(id, outcome));
    }
}

impl State {
    fn logf(&self, line: &str) {
        (self.log)(line);
    }

    fn send(&self, conn: u64, msg: &Msg) {
        if let Some(c) = self.conns.get(&conn) {
            c.out.push(msg.encode());
        }
    }

    fn display(&self, conn: u64) -> DisplayCaps {
        self.conns.get(&conn).map(|c| c.display).unwrap_or_default()
    }

    fn send_line(&self, conn: u64, line: &Arc<[u8]>) {
        if let Some(c) = self.conns.get(&conn) {
            c.out.push(line.clone());
        }
    }

    fn fail(&self, conn: u64, id: Raw, error: RpcError) {
        self.send(conn, &Msg::answer(id, Err(error)));
    }

    fn reply(&self, conn: u64, id: Raw, result: Raw) {
        self.send(conn, &Msg::answer(id, Ok(result)));
    }

    fn opted(&self, conn: u64) -> &OptIn {
        static NONE: OptIn = OptIn {
            agents: false,
            session: false,
            background: false,
            stop: false,
            rename: false,
            handoff: false,
            print: false,
        };
        self.conns.get(&conn).map_or(&NONE, |c| &c.opt_in)
    }

    /// Records when the Host went idle: no client and no live session.
    fn touch(&mut self) {
        let idle = self.conns.is_empty() && self.live.is_empty();
        match (idle, self.idle_since) {
            (true, None) => self.idle_since = Some(Instant::now()),
            (false, Some(_)) => self.idle_since = None,
            _ => {}
        }
    }

    fn put(&mut self, rec: SessionRecord) {
        if let Err(e) = self.index.put(rec.clone()) {
            self.logf(&format!("session {}: index: {e}", rec.id));
        }
    }

    fn config(&self) -> Result<ClientConfig, String> {
        (self.load_config)()
    }

    fn resolve(&self, cfg: &ClientConfig, id: &str) -> Option<(Agent, Arc<dyn Source>)> {
        self.sources
            .iter()
            .find_map(|src| src.resolve(cfg, id).map(|a| (a, src.clone())))
    }

    /// A client opened on a particular agent must never accidentally
    /// resume another agent's work. A connection with no default supports
    /// the all-agent picker. In either case cloud history is partitioned by
    /// the effective sign-in, including when an old generation is live.
    fn visible(&self, conn: u64, rec: &SessionRecord, scope: Option<&str>) -> bool {
        let Some(c) = self.conns.get(&conn) else {
            return false;
        };
        let default = c.default_agent.as_str();
        if !default.is_empty()
            && default != rec.agent
            && rec.agent.strip_prefix("local:") != Some(default)
            && !c.sessions.contains(&rec.id)
        {
            return false;
        }
        if rec.agent.starts_with(crate::cloud::PREFIX) {
            return rec.source.starts_with(crate::cloud::PREFIX)
                && c.cloud_scope.as_ref() == Some(&rec.source)
                && scope == Some(&rec.source);
        }
        !rec.source.starts_with(crate::cloud::PREFIX)
    }

    fn agents_of(&self, cfg: &ClientConfig) -> Vec<(Agent, Arc<dyn Source>)> {
        let mut out: Vec<_> = self
            .sources
            .iter()
            .flat_map(|src| src.agents(cfg).into_iter().map(|a| (a, src.clone())))
            .collect();
        out.sort_by(|a, b| a.0.id.cmp(&b.0.id));
        out
    }

    fn agents(&self) -> Vec<(Agent, Arc<dyn Source>)> {
        match self.config() {
            Ok(cfg) => self.agents_of(&cfg),
            Err(e) => {
                self.logf(&format!("config: {e}"));
                Vec::new()
            }
        }
    }

    fn release(&mut self, conn: u64) {
        let Some(c) = self.conns.remove(&conn) else {
            return;
        };
        c.out.close();
        for session in &c.sessions {
            self.leave(session, conn);
        }
        self.touch();
    }

    // ----- client requests -----

    fn request(&mut self, conn: u64, msg: Msg) {
        let Some(id) = msg.id.clone() else {
            return;
        };
        let p: Params = match msg.params.as_deref() {
            None => Params::default(),
            Some(params) => match serde_json::from_str(params.get()) {
                Ok(p) => p,
                Err(_) => {
                    let error = RpcError::new(INVALID_PARAMS, "params must be an object");
                    return self.fail(conn, id, error);
                }
            },
        };
        if msg.method == "initialize" {
            return self.initialize(conn, id, &msg);
        }
        if !self.conns.get(&conn).is_some_and(|c| c.initialized) {
            return self.fail(conn, id, RpcError::new(INVALID_REQUEST, "initialize first"));
        }
        // An already attached client keeps control of its own task. A
        // fresh lookup or join must match both the IPC caller and current
        // Host config, even when the picker predates a sign-in change.
        let sid = p.session();
        if !sid.is_empty()
            && !self
                .conns
                .get(&conn)
                .is_some_and(|c| c.sessions.contains(sid))
            && let Some(rec) = self
                .live
                .get(sid)
                .map(|s| &s.rec)
                .or_else(|| self.index.get(sid))
        {
            let scope = self.config().ok().as_ref().and_then(crate::cloud::scope);
            if !self.visible(conn, rec, scope.as_deref()) {
                return self.fail(
                    conn,
                    id,
                    RpcError::new(NOT_FOUND, format!("unknown session {sid}")),
                );
            }
        }
        let needs = |key: &str| {
            let why = format!("{} needs the {key} capability", msg.method);
            RpcError::new(METHOD_NOT_FOUND, why)
        };
        let opt_in = self.opted(conn);
        if opt_in.print
            && !matches!(
                msg.method.as_str(),
                "session/new" | "session/load" | "session/list" | "session/prompt"
            )
        {
            return self.fail(
                conn,
                id,
                ext_error(
                    "unsupportedCapability",
                    "this is a noninteractive connection",
                ),
            );
        }
        match msg.method.as_str() {
            "authenticate" => {
                let why = "Local Host offers no sign-in method: sign in with the agent's own CLI";
                self.fail(conn, id, RpcError::new(INVALID_PARAMS, why));
            }
            "session/new" => self.new_session(conn, id, &p),
            "session/load" => self.load_session(conn, id, p),
            "session/list" => self.list(conn, id, p),
            "session/close" => self.close(conn, id, &p),
            "session/prompt" => self.prompt(conn, id, &msg, &p),
            METHOD_AGENT_LIST if !opt_in.agents => self.fail(conn, id, needs(EXT_AGENTS)),
            METHOD_AGENT_LIST => self.agent_list(conn, id, &p),
            METHOD_STATUS | METHOD_ATTACH | METHOD_DETACH if !opt_in.session => {
                self.fail(conn, id, needs(EXT_SESSION));
            }
            METHOD_BACKGROUND if !opt_in.background => self.fail(conn, id, needs(EXT_BACKGROUND)),
            METHOD_STOP if !opt_in.session || !opt_in.stop => self.fail(conn, id, needs(EXT_STOP)),
            METHOD_STATUS => self.status_request(conn, id, &p),
            METHOD_ATTACH => self.attach(conn, id, &p),
            METHOD_DETACH => self.detach(conn, id, &msg, &p),
            METHOD_BACKGROUND => self.background(conn, id, &msg, &p),
            METHOD_STOP => self.stop_task(conn, id, &msg, &p),
            METHOD_RENAME if !opt_in.session || !opt_in.rename => {
                self.fail(conn, id, needs(EXT_RENAME))
            }
            METHOD_RENAME => self.rename(conn, id, &msg, &p),
            METHOD_HANDOFF if !opt_in.session || !opt_in.handoff || self.handoff.is_none() => {
                self.fail(conn, id, needs(EXT_HANDOFF));
            }
            METHOD_HANDOFF => self.write_handoff(conn, id, &msg, &p),
            "session/set_mode" | "session/set_config_option" | "session/set_model" => {
                self.forward(conn, id, &msg, &p);
            }
            // Other session methods would hand out native ids or change what
            // the Host keeps; extensions pass through.
            method
                if method.starts_with('_')
                    && !method.starts_with("_com.subagent/")
                    && !p.session().is_empty() =>
            {
                self.forward(conn, id, &msg, &p);
            }
            method => {
                let why = format!("{method} is not supported");
                self.fail(conn, id, RpcError::new(METHOD_NOT_FOUND, why));
            }
        }
    }

    fn initialize(&mut self, conn: u64, id: Raw, msg: &Msg) {
        if self.conns.get(&conn).is_some_and(|c| c.initialized) {
            return self.fail(
                conn,
                id,
                RpcError::new(INVALID_REQUEST, "already initialized"),
            );
        }
        #[derive(Deserialize)]
        struct Init {
            #[serde(default, rename = "clientCapabilities")]
            caps: Option<serde_json::Map<String, Value>>,
        }
        let Some(init) = decode::<Init>(msg.params.as_deref()) else {
            return self.fail(
                conn,
                id,
                RpcError::new(INVALID_PARAMS, "initialize: bad params"),
            );
        };
        let declared = Value::Object(init.caps.unwrap_or_default());
        let v1 = |key: &str| declared["_meta"][key]["version"] == 1;
        let opt_in = OptIn {
            agents: v1(EXT_AGENTS),
            session: v1(EXT_SESSION),
            background: v1(EXT_BACKGROUND),
            stop: v1(EXT_STOP),
            rename: v1(EXT_RENAME),
            handoff: v1(EXT_HANDOFF),
            print: v1(EXT_PRINT),
        };
        if declared["_meta"].get(EXT_PRINT).is_some() && !(opt_in.print && opt_in.session) {
            return self.fail(
                conn,
                id,
                ext_error(
                    "unsupportedCapability",
                    "print requires print and session v1",
                ),
            );
        }
        let caps = self.prompt_caps(conn);
        let Some(c) = self.conns.get_mut(&conn) else {
            return;
        };
        c.initialized = true;
        c.display = DisplayCaps::read(&declared);
        // The Host cannot route the later URL completion to its origin.
        c.display.url = false;
        c.opt_in = opt_in;
        let mut result = json!({
            "protocolVersion": 1,
            "agentCapabilities": {
                "loadSession": true,
                "promptCapabilities": caps,
                "mcpCapabilities": { "http": false, "sse": false },
                "sessionCapabilities": { "list": {}, "close": {} },
                "_meta": {
                    EXT_AGENTS: { "version": 1 },
                    EXT_SESSION: { "version": 1 },
                    EXT_BACKGROUND: { "version": 1 },
                    EXT_STOP: { "version": 1 },
                    EXT_RENAME: { "version": 1 },
                    EXT_PRINT: { "version": 1 },
                },
            },
            "agentInfo": { "name": "sub2agent-host", "title": "sub2agent Local Host", "version": self.version },
            "authMethods": [],
        });
        if self.handoff.is_some() {
            result["agentCapabilities"]["_meta"][EXT_HANDOFF] = json!({ "version": 1 });
        }
        self.reply(conn, id, raw(&result));
    }

    /// The prompt contents every agent this client may reach accepts: its
    /// default agent's, or what all available agents share.
    fn prompt_caps(&self, conn: u64) -> PromptCaps {
        let agents: Vec<_> = self.agents().into_iter().map(|(a, _)| a).collect();
        let default = self
            .conns
            .get(&conn)
            .map(|c| c.default_agent.clone())
            .unwrap_or_default();
        if default.starts_with(crate::cloud::PREFIX) {
            return self
                .config()
                .ok()
                .and_then(|cfg| self.resolve(&cfg, &default))
                .map(|(a, _)| a.prompt)
                .unwrap_or_default();
        }
        if !default.is_empty()
            && let Some(a) = crate::agents::find_agent(&agents, &default)
        {
            return a.prompt;
        }
        let available: Vec<_> = agents.iter().filter(|a| a.available).collect();
        if available.is_empty() {
            return PromptCaps::default();
        }
        PromptCaps {
            image: available.iter().all(|a| a.prompt.image),
            audio: available.iter().all(|a| a.prompt.audio),
            embedded_context: available.iter().all(|a| a.prompt.embedded_context),
        }
    }

    /// The agent of a new session: the client's `com.subagent/agentId` when
    /// it negotiated agents, else the connection's default, else the
    /// config's.
    fn pick_agent(&self, conn: u64, p: &Params) -> Result<(Agent, Arc<dyn Source>), RpcError> {
        let cfg = self
            .config()
            .map_err(|e| RpcError::new(INTERNAL, format!("client config: {e}")))?;
        let mut id = self
            .conns
            .get(&conn)
            .map(|c| c.default_agent.clone())
            .unwrap_or_default();
        let given = p.meta.as_ref().and_then(|m| m.get(META_AGENT_ID));
        if let Some(given) = given.filter(|_| self.opted(conn).agents) {
            id = decode::<String>(Some(given))
                .filter(|id| !id.is_empty())
                .ok_or_else(|| {
                    RpcError::new(INVALID_PARAMS, format!("{META_AGENT_ID} must be a string"))
                })?;
        }
        if id.is_empty() {
            id = format!("local:{}", cfg.default_agent);
        }
        if id.starts_with(crate::cloud::PREFIX) {
            let Some(scope) = crate::cloud::scope(&cfg) else {
                return Err(RpcError::new(
                    AUTH_REQUIRED,
                    "Run `sub login` to sign in to sub2agent.",
                ));
            };
            if self.conns.get(&conn).and_then(|c| c.cloud_scope.as_ref()) != Some(&scope) {
                return Err(RpcError::new(
                    AUTH_REQUIRED,
                    "The cloud sign-in changed. Reconnect with matching server and key settings.",
                ));
            }
        }
        let found = self.resolve(&cfg, &id);
        let (agent, source) =
            found.ok_or_else(|| RpcError::new(INVALID_PARAMS, format!("unknown agent {id}")))?;
        if !agent.available {
            let why = format!("{}: {}", agent.id, agent.reason);
            return Err(ext_error("providerUnavailable", why));
        }
        Ok((agent, source))
    }

    fn new_session(&mut self, conn: u64, id: Raw, p: &Params) {
        let ws = match workspace(p.cwd.as_deref().unwrap_or_default()) {
            Ok(ws) => ws,
            Err(why) => return self.fail(conn, id, RpcError::new(INVALID_PARAMS, why)),
        };
        let (agent, source) = match self.pick_agent(conn, p) {
            Ok(found) => found,
            Err(error) => return self.fail(conn, id, error),
        };
        let now = Utc::now();
        let rec = SessionRecord {
            id: random_id("s_"),
            workspace: ws,
            source: agent.source.clone(),
            agent: agent.id.clone(),
            harness: agent.harness.clone(),
            title: String::new(),
            created: now,
            updated: now,
            native_id: String::new(),
            outcome: String::new(),
        };
        self.start(conn, id, p, rec, agent, &source, false);
    }

    fn load_session(&mut self, conn: u64, id: Raw, p: Params) {
        let ws = match workspace(p.cwd.as_deref().unwrap_or_default()) {
            Ok(ws) => ws,
            Err(why) => return self.fail(conn, id, RpcError::new(INVALID_PARAMS, why)),
        };
        if let Some(rec) = self.index.get(p.session()).cloned() {
            return self.load_record(conn, id, &p, &ws, rec);
        }
        // Perhaps one of an agent's own program, as a list showed it.
        self.scan(conn, ws.clone(), usize::MAX, move |s, found| {
            let rec = s.index.get(p.session()).cloned().or_else(|| {
                s.not_indexed(found)
                    .map(|f| f.rec)
                    .find(|rec| rec.id == p.session())
            });
            match rec {
                Some(rec) => s.load_record(conn, id, &p, &ws, rec),
                None => {
                    let why = format!("unknown session {}", p.session());
                    s.fail(conn, id, RpcError::new(NOT_FOUND, why));
                }
            }
        });
    }

    /// Where the conversations of the agents in use are.
    fn places(&self) -> Vec<native::Place> {
        match (&self.native, self.config()) {
            (Some(homes), Ok(cfg)) => {
                let off = |id: &str| {
                    let mut entries = cfg.local.agents.iter();
                    entries.any(|a| a.disabled && id.strip_prefix("local:") == Some(&a.id))
                };
                let agents = self.agents_of(&cfg).into_iter();
                agents
                    .filter(|(a, _)| !off(&a.id))
                    .filter_map(|(a, _)| homes.place(&a))
                    .collect()
            }
            _ => Vec::new(),
        }
    }

    /// Looks for the conversations of the agents' own programs and goes on
    /// with them. Reading the files takes a while, so other requests are
    /// served meanwhile.
    fn scan(
        &mut self,
        conn: u64,
        ws: String,
        limit: usize,
        then: impl FnOnce(&mut State, Vec<Found>) + Send + 'static,
    ) {
        let places = self.places();
        let Some(host) = self.me.upgrade().filter(|_| !places.is_empty()) else {
            return then(self, Vec::new());
        };
        let work = move || {
            // A file nobody foresaw must not leave the client waiting.
            let found = std::panic::catch_unwind(|| native::scan(&places, &ws, limit));
            host.with(|s| {
                if s.conns.contains_key(&conn) {
                    then(s, found.unwrap_or_default());
                }
            });
        };
        let thread = std::thread::Builder::new().name("host-native".into());
        if let Err(e) = thread.spawn(work) {
            self.logf(&format!("native sessions: {e}"));
        }
    }

    /// Those of `found` that no session here stands for. One that came
    /// from the cloud is that cloud session.
    fn not_indexed(&self, found: Vec<Found>) -> impl Iterator<Item = Found> + use<> {
        let rows = self.index.list(None);
        let known: BTreeSet<String> = rows.iter().map(|r| r.native_id.clone()).collect();
        let new = move |f: &Found| !known.contains(&f.rec.native_id);
        found.into_iter().filter(new)
    }

    fn load_record(&mut self, conn: u64, id: Raw, p: &Params, ws: &str, rec: SessionRecord) {
        if ws != rec.workspace {
            let why = format!("session {} belongs to another workspace", rec.id);
            return self.fail(conn, id, RpcError::new(NOT_FOUND, why));
        }
        if let Some(generation) = p.meta.as_ref().and_then(|m| m.get(META_GENERATION)) {
            if !self.opted(conn).session {
                return self.fail(
                    conn,
                    id,
                    ext_error(
                        "unsupportedCapability",
                        "a guarded load requires the session extension",
                    ),
                );
            }
            let Some(expected) = decode::<String>(Some(generation)).filter(|g| !g.is_empty())
            else {
                return self.fail(
                    conn,
                    id,
                    RpcError::new(INVALID_PARAMS, "invalid generation"),
                );
            };
            if self
                .live
                .get(&rec.id)
                .is_none_or(|s| s.generation != expected)
            {
                return self.fail(
                    conn,
                    id,
                    ext_error("staleGeneration", "the selected session is no longer live"),
                );
            }
        }
        if let Some(live) = self.live.get(&rec.id) {
            // Already live: join it (spec §13.3).
            if live.clients.contains(&conn) {
                let why = format!("session {} is already open on this connection", rec.id);
                return self.fail(conn, id, RpcError::new(INVALID_REQUEST, why));
            }
            if live.opening() {
                let why = format!("session {} is still starting", rec.id);
                return self.fail(conn, id, ext_error("conflict", why));
            }
            if live.down.is_some() && !live.loads {
                // Its agent is gone for good. Joining would only cost the
                // client the conversation it has open.
                let why = format!("{} cannot load earlier sessions", live.agent.id);
                return self.fail(conn, id, ext_error("historyUnavailable", why));
            }
            if self.opted(conn).print && !live.accepts_print() {
                return self.fail(conn, id, ext_error("conflict", "This session is busy. Wait for the active turn to finish or start a new conversation."));
            }
            let setup = self.join(&rec.id, conn);
            self.reply(conn, id, raw(&setup));
            self.reissue_asks(&rec.id, conn);
            return;
        }
        let cfg = match self.config() {
            Ok(cfg) => cfg,
            Err(e) => {
                return self.fail(
                    conn,
                    id,
                    RpcError::new(INTERNAL, format!("client config: {e}")),
                );
            }
        };
        let found = self
            .resolve(&cfg, &rec.agent)
            .filter(|(a, _)| a.source == rec.source);
        let (agent, source) = match found {
            Some((a, src)) if a.available => (a, src),
            Some((a, _)) => {
                let why = format!("{}: {}", rec.agent, a.reason);
                return self.fail(conn, id, ext_error("providerUnavailable", why));
            }
            None => {
                let why = format!("{}: is no longer configured", rec.agent);
                return self.fail(conn, id, ext_error("providerUnavailable", why));
            }
        };
        if rec.native_id.is_empty() {
            let why = format!("session {} has no harness history", rec.id);
            return self.fail(conn, id, ext_error("historyUnavailable", why));
        }
        // One that is live has shown what this agent can do. Finding out
        // again could cost that one its account.
        let mut live = self.live.values();
        if !rec.outcome.is_empty()
            && live.any(|s| s.ready && !s.loads && s.same_agent(&rec.source, &agent.id))
        {
            let why = format!("{} cannot load earlier sessions", agent.id);
            return self.fail(conn, id, ext_error("historyUnavailable", why));
        }
        self.start(conn, id, p, rec, agent, &source, true);
    }

    /// Starts a session's agent and initializes it; the rest follows its
    /// answers.
    #[allow(clippy::too_many_arguments)]
    fn start(
        &mut self,
        conn: u64,
        id: Raw,
        p: &Params,
        rec: SessionRecord,
        agent: Agent,
        source: &Arc<dyn Source>,
        load: bool,
    ) {
        let generation = random_id("g_");
        let (process, link) = match self.launch(&rec, &agent, source) {
            Ok(started) => started,
            Err(why) => return self.fail(conn, id, ext_error("providerUnavailable", why)),
        };
        self.logf(&format!(
            "session {}: {} started in {} (generation {generation})",
            rec.id, agent.id, rec.workspace
        ));
        let sid = rec.id.clone();
        let display = self.display(conn);
        let session = Session {
            keep_title: load && !rec.title.is_empty(),
            rec,
            generation,
            agent,
            link,
            process,
            ready: false,
            down: None,
            offline: false,
            queued: false,
            leaving: p.meta_text(META_LEAVING),
            server_session: String::new(),
            loads: true,
            note: None,
            mcp_servers: mcp_or_empty(p.mcp_servers.as_ref()),
            meta: p.meta.as_ref().map(strip_meta).unwrap_or_default(),
            display,
            setup: Object::new(),
            clients: BTreeSet::from([conn]),
            next_call: 0,
            calls: HashMap::new(),
            task: None,
            queue: VecDeque::new(),
            asks: BTreeMap::new(),
            next_ask: 0,
            journal: Journal::new(self.outbox_limit),
            background: None,
            ops: VecDeque::new(),
            due: None,
            announced: String::new(),
        };
        self.live.insert(sid.clone(), session);
        if let Some(c) = self.conns.get_mut(&conn) {
            c.sessions.insert(sid.clone());
        }
        let client = Some((conn, id));
        self.initialize_agent(&sid, Start { client, load });
        self.touch();
    }

    fn list(&mut self, conn: u64, id: Raw, p: Params) {
        let ws = match p.cwd.as_deref().filter(|c| !c.is_empty()) {
            None => None,
            Some(cwd) => match workspace(cwd) {
                Ok(ws) => Some(ws),
                Err(why) => return self.fail(conn, id, RpcError::new(INVALID_PARAMS, why)),
            },
        };
        match ws {
            None => self.list_rows(conn, id, &p, None, Vec::new()),
            Some(ws) => self.scan(conn, ws.clone(), native::LISTED, move |s, found| {
                s.list_rows(conn, id, &p, Some(&ws), found);
            }),
        }
    }

    fn list_rows(&mut self, conn: u64, id: Raw, p: &Params, ws: Option<&str>, found: Vec<Found>) {
        let mut rows: Vec<Row> = self
            .index
            .list(ws)
            .into_iter()
            .map(|rec| self.indexed_row(rec, &found))
            .collect();
        rows.extend(self.not_indexed(found).map(|f| Row {
            rec: f.rec,
            native: true,
            elsewhere: f.open,
        }));
        let scope = self.config().ok().as_ref().and_then(crate::cloud::scope);
        rows.retain(|row| self.visible(conn, &row.rec, scope.as_deref()));
        rows.sort_by_key(|row| std::cmp::Reverse(row.rec.updated));
        let start = match p.cursor.as_deref().filter(|c| !c.is_empty()) {
            None => 0,
            Some(c) => match c.parse::<usize>() {
                Ok(n) if n <= rows.len() => n,
                _ => return self.fail(conn, id, RpcError::new(INVALID_PARAMS, "bad cursor")),
            },
        };
        let end = (start + LIST_PAGE).min(rows.len());
        let infos: Vec<_> = rows[start..end]
            .iter()
            .map(|row| {
                let r = &row.rec;
                let mut info = json!({
                    "sessionId": r.id,
                    "cwd": r.workspace,
                    "updatedAt": r.updated.to_rfc3339_opts(chrono::SecondsFormat::Secs, true),
                    "_meta": { META_AGENT_ID: r.agent },
                });
                if self.opted(conn).session
                    && let Value::Object(mut status) = self.status_of(r, None)
                {
                    status.retain(|k, _| {
                        matches!(
                            k.as_str(),
                            "runtime"
                                | "activity"
                                | "background"
                                | "attachments"
                                | "generation"
                                | "lastOutcome"
                        )
                    });
                    info["_meta"][META_STATUS] = Value::Object(status);
                }
                if row.native {
                    info["_meta"][META_NATIVE] = true.into();
                }
                if row.elsewhere {
                    info["_meta"][META_OPEN_ELSEWHERE] = true.into();
                }
                if !r.title.is_empty() {
                    info["title"] = r.title.clone().into();
                }
                info
            })
            .collect();
        let mut result = json!({ "sessions": infos });
        if end < rows.len() {
            result["nextCursor"] = end.to_string().into();
        }
        self.reply(conn, id, raw(&result));
    }

    /// An indexed session in a list, with what its own program did to it
    /// since.
    fn indexed_row(&self, rec: &SessionRecord, found: &[Found]) -> Row {
        let mut row = Row {
            rec: rec.clone(),
            native: false,
            elsewhere: false,
        };
        let same = |f: &&Found| f.rec.agent == rec.agent && f.rec.native_id == rec.native_id;
        if !self.live.contains_key(&rec.id)
            && let Some(f) = found.iter().find(same)
        {
            // The agent's last writes may come just after its turn ended.
            let later = f.rec.updated > rec.updated + chrono::Duration::seconds(5);
            row.elsewhere = f.open && (later || rec.harness == "claude");
            if later {
                row.rec.updated = f.rec.updated;
            }
        }
        row
    }

    fn close(&mut self, conn: u64, id: Raw, p: &Params) {
        let sid = p.session().to_string();
        let attached = self
            .live
            .get(&sid)
            .is_some_and(|s| s.clients.contains(&conn));
        if attached {
            let last = self.live.get(&sid).is_some_and(|s| s.clients.len() == 1);
            if last {
                self.end(&sid, "closed by client");
            } else {
                // Others still work in it: only this client leaves.
                self.detach_conn(&sid, conn);
                self.settle(&sid);
            }
            return self.reply(conn, id, raw(&json!({})));
        }
        if self.index.get(&sid).is_none() || self.live.contains_key(&sid) {
            let why = format!("session {sid} is not open on this connection");
            return self.fail(conn, id, RpcError::new(NOT_FOUND, why));
        }
        self.reply(conn, id, raw(&json!({})));
    }

    fn agent_list(&mut self, conn: u64, id: Raw, p: &Params) {
        if let Err(why) = workspace(p.cwd.as_deref().unwrap_or_default()) {
            return self.fail(conn, id, RpcError::new(INVALID_PARAMS, why));
        }
        let list: Vec<_> = self
            .agents()
            .into_iter()
            .map(|(a, _)| {
                let mut availability = json!({ "available": a.available });
                if !a.available {
                    availability["reason"] = a.reason.clone().into();
                }
                json!({
                    "id": a.id, "source": a.source, "harness": a.harness, "displayName": a.name,
                    "availability": availability,
                    "capabilities": { "promptCapabilities": a.prompt },
                })
            })
            .collect();
        self.reply(conn, id, raw(&json!({ "agents": list })));
    }

    /// A session's status as `conn` sees it; `None` for the shared part only.
    fn status(&self, sid: &str, conn: Option<u64>) -> Option<Value> {
        let rec = match self.live.get(sid) {
            Some(s) => &s.rec,
            None => self.index.get(sid)?,
        };
        Some(self.status_of(rec, conn))
    }

    fn status_of(&self, rec: &SessionRecord, conn: Option<u64>) -> Value {
        let s = self.live.get(&rec.id);
        let rec = s.map_or(rec, |s| &s.rec);
        let mut status = json!({
            "sessionId": rec.id,
            "runtime": "unloaded",
            "activity": "idle",
            "attachments": 0,
            "background": false,
            "pendingInteractions": [],
            "queued": 0,
        });
        if !rec.outcome.is_empty() {
            status["lastOutcome"] = rec.outcome.clone().into();
        }
        let Some(s) = s else {
            return status;
        };
        status["generation"] = s.generation.clone().into();
        s.runtime(&mut status);
        if s.offline {
            status["connection"] = "reconnecting".into();
        }
        status["attachments"] = s.clients.len().into();
        status["background"] = s.background.is_some().into();
        status["queued"] = s.queue.len().into();
        if let Some(task) = &s.task {
            status["activity"] = "running".into();
            status["activeTaskId"] = task.id.clone().into();
        }
        if !s.asks.is_empty() {
            status["activity"] = "waiting".into();
        }
        if let Some(conn) = conn {
            let mine: Vec<_> = s
                .asks
                .values()
                .filter_map(|a| a.sent.get(&conn))
                .filter_map(|id| decode::<Value>(Some(id)))
                .collect();
            status["pendingInteractions"] = mine.into();
        }
        status
    }

    fn status_request(&mut self, conn: u64, id: Raw, p: &Params) {
        match self.status(p.session(), Some(conn)) {
            Some(status) => self.reply(conn, id, raw(&status)),
            None => {
                let why = format!("unknown session {}", p.session());
                self.fail(conn, id, RpcError::new(NOT_FOUND, why));
            }
        }
    }

    /// Checks that `p` names the live generation of a session the Host knows.
    fn check_generation(&self, p: &Params) -> Result<String, RpcError> {
        let sid = p.session();
        let Some(s) = self.live.get(sid) else {
            if self.index.get(sid).is_none() {
                return Err(RpcError::new(NOT_FOUND, format!("unknown session {sid}")));
            }
            return Err(ext_error(
                "staleGeneration",
                format!("session {sid} is not live"),
            ));
        };
        match p.generation.as_deref() {
            None | Some("") => Err(RpcError::new(INVALID_PARAMS, "generation is required")),
            Some(g) if g != s.generation => Err(ext_error(
                "staleGeneration",
                format!("session {sid} is now at generation {}", s.generation),
            )),
            Some(_) if s.opening() => Err(ext_error(
                "conflict",
                format!("session {sid} is still starting"),
            )),
            Some(_) => Ok(sid.to_string()),
        }
    }

    fn attach(&mut self, conn: u64, id: Raw, p: &Params) {
        let sid = match self.check_generation(p) {
            Ok(sid) => sid,
            Err(error) => return self.fail(conn, id, error),
        };
        let joined = !self
            .live
            .get(&sid)
            .is_some_and(|s| s.clients.contains(&conn));
        let setup = if joined {
            self.join(&sid, conn)
        } else {
            self.setup(&sid, conn)
        };
        let mut result = self.status(&sid, Some(conn)).unwrap_or_default();
        if let Value::Object(fields) = &mut result {
            for (k, v) in setup {
                if let Some(v) = decode(Some(&v)) {
                    fields.entry(k).or_insert(v);
                }
            }
        }
        self.reply(conn, id, raw(&result));
        if joined {
            self.reissue_asks(&sid, conn);
        }
    }

    /// Runs `act` once per operation id: a retry with the same input gets
    /// the recorded outcome, other input under the same id is an error.
    fn once(
        &mut self,
        sid: &str,
        op: &str,
        digest: [u8; 32],
        act: impl FnOnce(&mut Self) -> Result<Raw, RpcError>,
    ) -> Result<Raw, RpcError> {
        if let Some(s) = self.live.get(sid)
            && let Some(done) = s.ops.iter().find(|o| o.id == op)
        {
            if done.digest != digest {
                let why = format!("operation {op} was used with other input");
                return Err(ext_error("conflict", why));
            }
            if let Some(outcome) = &done.outcome {
                return outcome.clone();
            }
        }
        let outcome = act(self)?;
        if let Some(s) = self.live.get_mut(sid) {
            s.remember(op, digest, Ok(outcome.clone()));
        }
        Ok(outcome)
    }

    fn operation(p: &Params) -> Result<String, RpcError> {
        p.operation_id
            .clone()
            .filter(|o| !o.is_empty())
            .ok_or_else(|| RpcError::new(INVALID_PARAMS, "operationId is required"))
    }

    fn detach(&mut self, conn: u64, id: Raw, msg: &Msg, p: &Params) {
        let outcome = Self::operation(p).and_then(|op| {
            let sid = self.check_generation(p)?;
            let digest = digest(&msg.method, msg.params.as_ref());
            self.once(&sid, &op, digest, |s| {
                let session = s.live.get(&sid);
                if !session.is_some_and(|x| x.clients.contains(&conn)) {
                    let why = format!("session {sid} is not open on this connection");
                    return Err(RpcError::new(NOT_FOUND, why));
                }
                let unattended = session.is_some_and(|x| {
                    x.clients.len() == 1
                        && (!x.queue.is_empty() || x.task.is_some() && x.background.is_none())
                });
                if unattended {
                    let why = "work is running: stop it, or continue it in the background";
                    return Err(ext_error("decisionRequired", why));
                }
                s.detach_conn(&sid, conn);
                s.settle(&sid);
                Ok(raw(&s.status(&sid, None).unwrap_or_default()))
            })
        });
        self.send(conn, &Msg::answer(id, outcome));
    }

    fn background(&mut self, conn: u64, id: Raw, msg: &Msg, p: &Params) {
        let outcome = Self::operation(p).and_then(|op| {
            let sid = self.check_generation(p)?;
            let digest = digest(&msg.method, msg.params.as_ref());
            self.once(&sid, &op, digest, |s| {
                let Some(session) = s.live.get(&sid) else {
                    return Err(ext_error("staleGeneration", "the session has ended"));
                };
                if !session.clients.contains(&conn) {
                    let why = format!("session {sid} is not open on this connection");
                    return Err(RpcError::new(NOT_FOUND, why));
                }
                if session.stopping() {
                    return Err(ext_error("staleTask", "the turn is stopping"));
                }
                let task = session.task.as_ref().map(|t| t.id.clone());
                let Some(task) = task.filter(|t| Some(t.as_str()) == p.task_id.as_deref()) else {
                    return Err(ext_error("staleTask", "that task is no longer running"));
                };
                let queued = session.queue.len();
                let discard = p.queued.as_deref() == Some("discard");
                if queued > 0 && !discard {
                    // Queued prompts never inherit the grant (spec §13.4).
                    let why = format!("{queued} queued prompt(s): discard them or wait");
                    return Err(ext_error("decisionRequired", why));
                }
                s.drop_queue(&sid, None);
                if let Some(session) = s.live.get_mut(&sid) {
                    session.background = Some(task.clone());
                }
                s.detach_conn(&sid, conn);
                s.settle(&sid);
                Ok(raw(
                    &json!({ "taskId": task, "disposition": "background", "discarded": queued }),
                ))
            })
        });
        self.send(conn, &Msg::answer(id, outcome));
    }

    /// Change only the Host index. Never send the name as a prompt, a
    /// command or an untrusted override to the underlying agent.
    fn rename(&mut self, conn: u64, id: Raw, msg: &Msg, p: &Params) {
        let outcome = Self::operation(p).and_then(|op| {
            let sid = self.check_generation(p)?;
            if self
                .live
                .get(&sid)
                .is_none_or(|s| !s.clients.contains(&conn))
            {
                return Err(RpcError::new(NOT_FOUND, "the session is not attached"));
            }
            let digest = digest(&msg.method, msg.params.as_ref());
            self.once(&sid, &op, digest, |state| {
                let Some(session) = state.live.get_mut(&sid) else {
                    return Err(ext_error("staleGeneration", "the session has ended"));
                };
                let params: Value = decode(msg.params.as_deref()).unwrap_or_default();
                let title = validated_title(&params["title"])?;
                let mut row = session.rec.clone();
                row.title = title.to_owned();
                row.updated = Utc::now();
                // An interrupted process still needs a crash marker.
                if session.task.is_some() {
                    row.outcome = "interrupted".into();
                }
                state
                    .index
                    .put(row.clone())
                    .map_err(|e| RpcError::new(INTERNAL, format!("session index: {e}")))?;
                session.rec.title = row.title;
                session.rec.updated = row.updated;
                session.keep_title = true;
                let result = raw(&json!({
                    "sessionId":sid, "generation":session.generation, "title":title
                }));
                let update: Arc<[u8]> = session.title_update().encode().into();
                for client in &session.clients {
                    if let Some(c) = state.conns.get(client).filter(|c| !c.opt_in.print) {
                        c.out.push(update.clone());
                    }
                }
                Ok(result)
            })
        });
        self.send(conn, &Msg::answer(id, outcome));
    }

    /// Writes what was said here, and in the project's other conversations
    /// unless the user left those out, for another agent to read.
    fn write_handoff(&mut self, conn: u64, id: Raw, msg: &Msg, p: &Params) {
        let job = self.check_generation(p).and_then(|sid| {
            let params: Value = decode(msg.params.as_deref()).unwrap_or_default();
            let Some(project) = params["project"].as_bool() else {
                let why = "project must be true or false";
                return Err(RpcError::new(INVALID_PARAMS, why));
            };
            self.handoff_job(conn, &sid, project)
        });
        let (job, host) = match (job, self.me.upgrade()) {
            (Ok(job), Some(host)) => (job, host),
            (Err(e), _) => return self.fail(conn, id, e),
            (_, None) => return,
        };
        let work = move || {
            let made = std::panic::catch_unwind(AssertUnwindSafe(|| handoff::write(job)))
                .unwrap_or_else(|_| Err("a conversation could not be read".into()));
            host.with(|s| match made {
                _ if !s.conns.contains_key(&conn) => {}
                Ok(made) => s.reply(conn, id, raw(&made)),
                Err(why) => s.fail(conn, id, RpcError::new(INTERNAL, why)),
            });
        };
        let thread = std::thread::Builder::new().name("host-handoff".into());
        if let Err(e) = thread.spawn(work) {
            self.logf(&format!("handoff: {e}"));
        }
    }

    fn handoff_job(&self, conn: u64, sid: &str, project: bool) -> Result<handoff::Job, RpcError> {
        let internal = |why: String| RpcError::new(INTERNAL, why);
        let attached = self.live.get(sid).filter(|s| s.clients.contains(&conn));
        let Some(session) = attached else {
            return Err(RpcError::new(NOT_FOUND, "the session is not attached"));
        };
        let Some(dir) = self.handoff.clone() else {
            return Err(internal("handoff is not set up".into()));
        };
        let cfg = self.config().map_err(internal)?;
        let policy = sub_gate::Policy {
            shell: sub_gate::Shell::Deny,
            deny_paths: cfg.policy.deny_paths.clone(),
            add_dirs: Vec::new(),
        };
        let workspace = session.rec.workspace.clone();
        let home = self.native.as_ref().map(|homes| homes.home.as_path());
        let gate = sub_gate::Gate::new(Path::new(&workspace), home, policy)
            .map_err(|e| internal(e.to_string()))?;
        let live = |s: &Session| handoff::Live {
            rec: s.rec.clone(),
            updates: s.journal.lines.iter().map(display::Update::line).collect(),
            truncated: s.journal.truncated,
        };
        // Another sign-in's conversations stay with it.
        let scope = crate::cloud::scope(&cfg);
        let own = |rec: &SessionRecord| {
            !rec.source.starts_with(crate::cloud::PREFIX) || scope.as_ref() == Some(&rec.source)
        };
        let others = project.then(|| {
            let same = |s: &&Session| {
                s.rec.id != sid && s.rec.workspace == workspace && !s.opening() && own(&s.rec)
            };
            self.live.values().filter(same).map(live).collect()
        });
        let (known, foreign): (Vec<_>, Vec<_>) = self
            .index
            .list(Some(&workspace))
            .into_iter()
            .cloned()
            .partition(own);
        Ok(handoff::Job {
            dir,
            gate,
            current: live(session),
            others,
            places: self.places(),
            known,
            hidden: foreign.into_iter().map(|rec| rec.native_id).collect(),
            workspace,
        })
    }

    /// An explicit stop is bound to the task the user saw. It must not
    /// cancel a successor which started while the dialog was open.
    fn stop_task(&mut self, conn: u64, id: Raw, msg: &Msg, p: &Params) {
        let outcome = Self::operation(p).and_then(|op| {
            let sid = self.check_generation(p)?;
            let digest = digest(&msg.method, msg.params.as_ref());
            self.once(&sid, &op, digest, |s| {
                let Some(session) = s.live.get(&sid).filter(|x| x.clients.contains(&conn)) else {
                    return Err(RpcError::new(NOT_FOUND, "the session is not attached"));
                };
                let Some(task) = session
                    .task
                    .as_ref()
                    .filter(|t| Some(t.id.as_str()) == p.task_id.as_deref())
                else {
                    return Err(ext_error("staleTask", "that task is no longer running"));
                };
                let task = task.id.clone();
                let discarded = session.queue.len();
                s.cancel_task(&sid);
                s.drop_queue(&sid, None);
                s.settle(&sid);
                Ok(raw(
                    &json!({ "taskId":task, "disposition":"stopping", "discarded":discarded }),
                ))
            })
        });
        self.send(conn, &Msg::answer(id, outcome));
    }

    /// Once cancellation is sent, neither a reconnect nor an uncooperative
    /// agent can revive that task or extend its cancellation deadline.
    fn cancel_task(&mut self, sid: &str) {
        let Some(s) = self
            .live
            .get_mut(sid)
            .filter(|s| s.task.is_some() && !s.stopping())
        else {
            return;
        };
        s.background = None;
        s.due = Some((Instant::now() + self.timers.cancel_grace, Due::Cancelled));
        s.notify(
            "session/cancel",
            raw(&json!({ "sessionId": s.rec.native_id })),
        );
        self.close_asks(sid, None);
    }

    /// Passes a request to the session's agent and its answer back.
    fn forward(&mut self, conn: u64, id: Raw, msg: &Msg, p: &Params) {
        let sid = p.session();
        let Some(s) = self.live.get_mut(sid).filter(|s| s.clients.contains(&conn)) else {
            let why = format!("session {sid} is not open on this connection");
            return self.fail(conn, id, RpcError::new(NOT_FOUND, why));
        };
        if s.opening() {
            let why = format!("session {sid} is still starting");
            return self.fail(conn, id, RpcError::new(INVALID_REQUEST, why));
        }
        if s.down.is_some() {
            let why = "The agent is not connected. Send a message to resume the session first";
            return self.fail(conn, id, ext_error("interrupted", why));
        }
        if msg.method == "session/set_config_option"
            && (!s.display.boolean || !self.conns.get(&conn).is_some_and(|c| c.display.boolean))
            && display::sets_boolean(msg.params.as_ref(), &s.setup)
        {
            return self.fail(
                conn,
                id,
                RpcError::new(INVALID_PARAMS, "boolean options were not negotiated"),
            );
        }
        let params = rewrite_params(msg.params.as_ref(), &s.rec.native_id);
        let call = Call::Forward {
            conn,
            id,
            method: msg.method.clone(),
            params: params.clone(),
        };
        s.call(&msg.method, params, call);
    }

    fn prompt(&mut self, conn: u64, id: Raw, msg: &Msg, p: &Params) {
        let sid = p.session().to_string();
        if self.opted(conn).print
            && !self
                .live
                .get(&sid)
                .is_some_and(|s| s.clients.contains(&conn) && s.accepts_print())
        {
            return self.fail(
                conn,
                id,
                ext_error(
                    "conflict",
                    "The session changed or is busy. Check sub sessions before retrying.",
                ),
            );
        }
        let Some(s) = self
            .live
            .get_mut(&sid)
            .filter(|s| s.clients.contains(&conn))
        else {
            let why = format!("session {sid} is not open on this connection");
            return self.fail(conn, id, RpcError::new(NOT_FOUND, why));
        };
        if s.opening() {
            let why = format!("session {sid} is still starting");
            return self.fail(conn, id, RpcError::new(INVALID_REQUEST, why));
        }
        let op = p.meta_text(META_OPERATION_ID).filter(|id| !id.is_empty());
        if p.meta
            .as_ref()
            .is_some_and(|m| m.contains_key(META_OPERATION_ID))
            && op.is_none()
        {
            return self.fail(
                conn,
                id,
                RpcError::new(INVALID_PARAMS, "invalid operationId"),
            );
        }
        let pending = if let Some(op) = &op {
            if p.meta_text(META_GENERATION).as_deref() != Some(s.generation.as_str()) {
                let why = format!("session {sid} is now at generation {}", s.generation);
                return self.fail(conn, id, ext_error("staleGeneration", why));
            }
            let digest = digest(&msg.method, msg.params.as_ref());
            if let Some(done) = s.ops.iter().find(|o| &o.id == op) {
                if done.digest != digest {
                    let why = format!("operation {op} was used with other input");
                    return self.fail(conn, id, ext_error("conflict", why));
                }
                // A retry: never run it again.
                match &done.outcome {
                    Some(outcome) => {
                        let line = Msg::answer(id, outcome.clone()).encode();
                        if let Some(c) = self.conns.get(&conn) {
                            c.out.push(line);
                        }
                        return;
                    }
                    None => {
                        let waiting = s.task.as_mut().filter(|t| t.op.as_ref() == Some(op));
                        if let Some(task) = waiting {
                            task.waiters.push((conn, id));
                        } else if let Some(queued) =
                            s.queue.iter_mut().find(|q| q.op.as_ref() == Some(op))
                        {
                            queued.waiters.push((conn, id));
                        }
                        return;
                    }
                }
            }
            Some(Op {
                id: op.clone(),
                digest,
                outcome: None,
            })
        } else {
            None
        };
        if s.stopping() {
            return self.fail(
                conn,
                id,
                ext_error("conflict", "the current turn is stopping"),
            );
        }
        if s.queue.len() >= MAX_QUEUED {
            let why = format!("{MAX_QUEUED} prompts are already waiting in session {sid}");
            return self.fail(conn, id, RpcError::new(INVALID_REQUEST, why));
        }
        if let Some(pending) = pending {
            s.ops.push_back(pending);
        }
        s.queue.push_back(Prompt {
            from: conn,
            waiters: vec![(conn, id)],
            params: msg.params.clone().unwrap_or_else(null),
            op,
            shown: false,
        });
        self.next_task(&sid);
        self.recover(&sid);
        self.settle(&sid);
    }

    /// Starts the next queued prompt when none runs.
    fn next_task(&mut self, sid: &str) {
        self.next += 1;
        let task_id = format!("t_{}", self.next);
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        if s.task.is_some() || !s.ready || s.clients.is_empty() {
            return;
        }
        let Some(prompt) = s.queue.pop_front() else {
            return;
        };
        // Admission is serialized with load. Invalidate any other script
        // that loaded while the session was idle *before* the first echo.
        // A delayed prompt from a loser cannot start even after this turn.
        let script = self
            .conns
            .get(&prompt.from)
            .and_then(|c| c.opt_in.print.then_some(prompt.from));
        s.clients.retain(|conn| {
            if *conn != prompt.from
                && let Some(c) = self.conns.get_mut(conn)
                && c.opt_in.print
            {
                c.sessions.remove(sid);
                return false;
            }
            true
        });
        if s.rec.title.is_empty() {
            s.rec.title = prompt_title(&prompt.params);
        }
        // Should the Host die during the task, the index says so already.
        let mut ahead = s.rec.clone();
        ahead.outcome = "interrupted".into();
        ahead.updated = Utc::now();
        // Everyone sees the input that now runs, as the agent replays it.
        let noted = s
            .note
            .as_deref()
            .and_then(|note| recovery::with_note(&prompt.params, note));
        let note = noted.as_ref().and_then(|_| s.note.take());
        let sent = noted.as_ref().unwrap_or(&prompt.params);
        let mut blocks: Value = decode(Some(sent)).unwrap_or_default();
        let mut echoes = Vec::new();
        let mut fingerprints = VecDeque::new();
        for block in blocks["prompt"].as_array_mut().into_iter().flatten() {
            fingerprints.push_back(block_digest(block));
            if prompt.shown || context_note(block) {
                continue;
            }
            let params = json!({
                "sessionId": sid,
                "update": { "sessionUpdate": "user_message_chunk", "content": block.take() },
                "_meta": { META_TASK_ID: task_id },
            });
            let line: Arc<[u8]> = Msg::notification("session/update", raw(&params))
                .encode()
                .into();
            s.journal.push(Update::all(line.clone()));
            echoes.push(line);
        }
        let params = rewrite_params(Some(sent), &s.rec.native_id);
        s.call("session/prompt", params, Call::Prompt(task_id.clone()));
        s.task = Some(Task {
            id: task_id,
            from: prompt.from,
            params: prompt.params,
            note,
            tools: Tools::default(),
            script,
            echoes: fingerprints,
            waiters: prompt.waiters,
            op: prompt.op,
        });
        let clients: Vec<_> = s.clients.iter().copied().collect();
        for conn in clients {
            if conn != prompt.from || self.opted(conn).session {
                for line in &echoes {
                    self.send_line(conn, line);
                }
            }
        }
        self.put(ahead);
    }

    /// Records how a task ended and answers those waiting for it.
    fn finish_task(&mut self, sid: &str, outcome: Result<Raw, RpcError>) {
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        let Some(task) = s.task.take() else {
            return;
        };
        let stop: Option<String> = outcome
            .as_ref()
            .ok()
            .and_then(|r| decode::<Value>(Some(r)))
            .and_then(|v| v.get("stopReason")?.as_str().map(String::from))
            .filter(|r| !r.is_empty());
        let failed = match &outcome {
            Err(e) if e.reason().as_deref() == Some("interrupted") => "interrupted",
            _ => "failed",
        };
        s.rec.outcome = stop.unwrap_or_else(|| failed.into());
        s.rec.updated = Utc::now();
        let rec = s.rec.clone();
        s.complete(task.op.as_deref(), &outcome);
        s.background = None;
        s.due = None;
        // Remove the script before another terminal's queued turn can
        // broadcast input, output or a new request to its old connection.
        if let Some(owner) = task.script {
            self.detach_conn(sid, owner);
        }
        let alone = self.live.get(sid).is_none_or(|s| s.clients.is_empty());
        self.put(rec);
        for (conn, id) in task.waiters {
            self.send(conn, &Msg::answer(id, outcome.clone()));
        }
        self.close_asks(sid, None);
        if alone {
            // Neither background permission nor the reconnect grace
            // authorizes a new task without an attached client.
            self.drop_queue(sid, None);
        }
        self.next_task(sid);
    }

    /// Answers queued prompts as cancelled: all, or those of one client.
    fn drop_queue(&mut self, sid: &str, from: Option<u64>) {
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        let (gone, kept) = std::mem::take(&mut s.queue)
            .into_iter()
            .partition(|q| from.is_none_or(|c| c == q.from));
        s.queue = kept;
        let result = Ok(raw(&json!({ "stopReason": "cancelled" })));
        for q in gone {
            s.complete(q.op.as_deref(), &result);
            for (conn, id) in q.waiters {
                if let Some(c) = self.conns.get(&conn) {
                    c.out.push(Msg::answer(id, result.clone()).encode());
                }
            }
        }
    }

    // ----- client answers and notifications -----

    fn answer(&mut self, conn: u64, msg: Msg) {
        let Some(id) = msg.id.clone() else {
            return;
        };
        let key = id_key(&id);
        let Some((sid, n)) = self.conns.get_mut(&conn).and_then(|c| c.asks.remove(&key)) else {
            return; // stale or unknown: never delivered twice
        };
        let Some(ask) = self.live.get_mut(&sid).and_then(|s| s.asks.get_mut(&n)) else {
            return;
        };
        ask.sent.remove(&conn);
        let outcome = msg.outcome();
        let valid = match (&outcome, &ask.options) {
            (Err(_), _) => false,
            (Ok(result), None) if ask.method == "elicitation/create" => {
                display::valid_form_reply(&ask.params, result)
            }
            (Ok(_), None) => true,
            (Ok(result), Some(options)) => {
                let v: Value = decode(Some(result)).unwrap_or_default();
                match v.pointer("/outcome/outcome").and_then(Value::as_str) {
                    Some("cancelled") => true,
                    Some("selected") => v
                        .pointer("/outcome/optionId")
                        .and_then(Value::as_str)
                        .is_some_and(|o| options.contains(o)),
                    _ => false,
                }
            }
        };
        if valid {
            self.settle_ask(&sid, n, outcome);
        } else {
            let error = outcome.err().unwrap_or_else(|| {
                RpcError::new(INVALID_PARAMS, "the answer does not match the request")
            });
            ask.failed = Some(error.clone());
            if ask.sent.is_empty() {
                // Nobody else may answer: the agent learns it failed.
                self.settle_ask(&sid, n, Err(error));
            }
        }
        self.settle(&sid);
    }

    /// Gives an ask its outcome and withdraws it from the other clients.
    fn settle_ask(&mut self, sid: &str, n: u64, outcome: Result<Raw, RpcError>) {
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        let Some(ask) = s.asks.remove(&n) else {
            return;
        };
        s.to_agent(ask.agent_id, outcome);
        for (conn, local) in ask.sent {
            if let Some(c) = self.conns.get_mut(&conn) {
                c.asks.remove(&id_key(&local));
                let params = json!({ "requestId": local });
                c.out
                    .push(Msg::notification("$/cancel_request", raw(&params)).encode());
            }
        }
    }

    /// Withdraws open asks: all of a session, or one by the agent's id. The
    /// agent hears that each was cancelled; never approved for want of an
    /// answer.
    fn close_asks(&mut self, sid: &str, agent_id: Option<&str>) {
        let Some(s) = self.live.get(sid) else {
            return;
        };
        let open: Vec<_> = s
            .asks
            .iter()
            .filter(|(_, a)| agent_id.is_none_or(|k| id_key(&a.agent_id) == k))
            .map(|(n, a)| (*n, a.method.clone()))
            .collect();
        for (n, method) in open {
            let outcome = match (method.as_str(), agent_id) {
                ("session/request_permission", None) => Ok(cancelled_outcome()),
                ("elicitation/create", None) => Ok(display::cancel_form()),
                _ => Err(RpcError::new(CANCELLED, "cancelled")),
            };
            self.settle_ask(sid, n, outcome);
        }
    }

    fn notification(&mut self, conn: u64, msg: Msg) {
        let p: Params = decode(msg.params.as_deref()).unwrap_or_default();
        let sid = p.session().to_string();
        let Some(s) = self
            .live
            .get(&sid)
            .filter(|s| s.clients.contains(&conn) && !s.opening())
        else {
            return;
        };
        if self.opted(conn).print && s.task.as_ref().and_then(|task| task.script) != Some(conn) {
            return;
        }
        if msg.method != "session/cancel" {
            if s.down.is_some() {
                return;
            }
            let params = rewrite_params(msg.params.as_ref(), &s.rec.native_id);
            return s.notify(&msg.method, params);
        }
        // Cancels the running task and this client's waiting prompts.
        self.cancel_task(&sid);
        self.drop_queue(&sid, Some(conn));
        self.give_up(&sid);
        self.settle(&sid);
    }

    // ----- joining and leaving -----

    fn setup(&self, sid: &str, conn: u64) -> Object {
        let mut setup = self
            .live
            .get(sid)
            .map(|s| s.setup.clone())
            .unwrap_or_default();
        display::filter_setup(&mut setup, self.display(conn));
        if self.live.get(sid).is_some_and(|s| s.journal.truncated) {
            setup.insert(
                "_meta".into(),
                raw(&json!({ "com.subagent/historyTruncated": true })),
            );
        }
        setup
    }

    /// Adds a client to a live session: it gets what happened so far, as
    /// one snapshot, and the setup for its reply.
    fn join(&mut self, sid: &str, conn: u64) -> Object {
        let setup = self.setup(sid, conn);
        let Some(s) = self.live.get_mut(sid) else {
            return setup;
        };
        s.clients.insert(conn);
        if let Some(c) = self.conns.get_mut(&conn) {
            c.sessions.insert(sid.into());
            // Session/load is a setup handshake for -p, never a replay.
            if !c.opt_in.print {
                for update in &s.journal.lines {
                    if let Some(line) = update.for_viewer(c.display) {
                        c.out.push(line);
                    }
                }
                if s.keep_title {
                    c.out.push(s.title_update().encode());
                }
            }
        }
        // Replay and the current turn snapshot form one ordered prefix.
        // A joining UI must know the turn is active before load completes.
        self.recover(sid);
        self.settle(sid);
        setup
    }

    /// Puts the open asks to a client that joined.
    fn reissue_asks(&mut self, sid: &str, conn: u64) {
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        let Some(c) = self.conns.get_mut(&conn) else {
            return;
        };
        let script = s.task.as_ref().and_then(|task| task.script);
        if (c.opt_in.print || script.is_some()) && script != Some(conn) {
            return;
        }
        for (n, ask) in &mut s.asks {
            if ask.sent.contains_key(&conn)
                || (ask.method == "elicitation/create" && !c.display.form)
            {
                continue;
            }
            c.next_ask += 1;
            let local = raw(&format!("h{}", c.next_ask));
            c.asks.insert(id_key(&local), (sid.into(), *n));
            ask.sent.insert(conn, local.clone());
            c.out
                .push(Msg::request(local, &ask.method, ask.params.clone()).encode());
        }
    }

    /// Removes a client from a session; its asks go to the others.
    fn detach_conn(&mut self, sid: &str, conn: u64) {
        let mut client = self.conns.get_mut(&conn);
        if let Some(c) = &mut client {
            c.sessions.remove(sid);
            c.asks.retain(|_, (s, _)| s != sid);
        }
        if let Some(s) = self.live.get_mut(sid) {
            s.clients.remove(&conn);
            for ask in s.asks.values_mut() {
                if let (Some(local), Some(c)) = (ask.sent.remove(&conn), &client) {
                    let params = json!({ "requestId": local });
                    c.out
                        .push(Msg::notification("$/cancel_request", raw(&params)).encode());
                }
            }
        }
    }

    /// A client went away without a word.
    fn leave(&mut self, sid: &str, conn: u64) {
        self.detach_conn(sid, conn);
        // An interrupted script never grants background continuation, and
        // another terminal must not take over its unanswered permission.
        if self
            .live
            .get(sid)
            .and_then(|s| s.task.as_ref())
            .and_then(|t| t.script)
            == Some(conn)
        {
            self.cancel_task(sid);
        }
        // An ask only the leaver had failed to answer gets its error now.
        let failed: Vec<_> = self
            .live
            .get(sid)
            .map(|s| {
                s.asks
                    .iter()
                    .filter(|(_, a)| a.sent.is_empty() && !s.clients.is_empty())
                    .filter_map(|(n, a)| a.failed.clone().map(|e| (*n, e)))
                    .collect()
            })
            .unwrap_or_default();
        for (n, error) in failed {
            self.settle_ask(sid, n, Err(error));
        }
        self.settle(sid);
    }

    /// Sets the session's timer from its state, ends a session that never
    /// started for anyone, and tells clients what changed.
    fn settle(&mut self, sid: &str) {
        let timers = self.timers;
        let Some(s) = self.live.get_mut(sid) else {
            self.touch();
            return;
        };
        if s.opening() && s.clients.is_empty() {
            return self.end(sid, "client left");
        }
        let now = Instant::now();
        let current = s.due.map(|(_, d)| d);
        s.due = if s.stopping() {
            s.due
        } else if !s.clients.is_empty() || s.background.is_some() {
            None
        } else if s.task.is_some() || !s.queue.is_empty() {
            match current {
                Some(Due::Reconnect) => s.due,
                _ => Some((now + timers.reconnect, Due::Reconnect)),
            }
        } else if current == Some(Due::Unload) {
            s.due
        } else {
            Some((now + timers.unload, Due::Unload))
        };
        self.announce(sid);
        self.touch();
        self.make_room();
    }

    fn announce(&mut self, sid: &str) {
        let Some(shared) = self.status(sid, None) else {
            return;
        };
        let text = shared.to_string();
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        if s.announced == text {
            return;
        }
        s.announced = text;
        let clients: Vec<_> = s.clients.iter().copied().collect();
        for conn in clients {
            if self.opted(conn).session
                && let Some(status) = self.status(sid, Some(conn))
            {
                self.send(
                    conn,
                    &Msg::notification(METHOD_STATUS_CHANGED, raw(&status)),
                );
            }
        }
    }

    fn expire(&mut self, sid: &str, due: Due) {
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        s.due = None;
        match due {
            Due::Reconnect if s.task.is_some() => {
                // Nobody came back: unattended foreground work stops.
                self.logf(&format!("session {sid}: no client came back: cancelling"));
                self.cancel_task(sid);
                self.drop_queue(sid, None);
                self.announce(sid);
            }
            Due::Reconnect => {
                self.drop_queue(sid, None);
                self.settle(sid);
            }
            Due::Cancelled if s.offline => {
                // Its tools are stopped and the cancel goes out first.
                let result = raw(&json!({ "stopReason": "cancelled" }));
                self.finish_task(sid, Ok(result));
                self.settle(sid);
            }
            Due::Cancelled => self.lost(sid, &Loss::Stuck),
            Due::Unload => self.end(sid, "idle"),
        }
    }

    /// Stops a session: pending requests fail, open asks close, a running
    /// task is recorded as interrupted and the agent is stopped.
    fn end(&mut self, sid: &str, why: &str) {
        self.close_asks(sid, None);
        let Some(mut s) = self.live.remove(sid) else {
            return;
        };
        for conn in &s.clients {
            if let Some(c) = self.conns.get_mut(conn) {
                c.sessions.remove(sid);
                c.asks.retain(|_, (x, _)| x != sid);
            }
        }
        let error = RpcError::new(INTERNAL, format!("session ended: {why}"));
        if let Some(task) = s.task.take() {
            if s.ready {
                s.rec.outcome = "interrupted".into();
                s.rec.updated = Utc::now();
            }
            for (conn, id) in task.waiters {
                self.fail(conn, id, error.clone());
            }
        }
        if !s.opening() {
            // Whatever ran is recorded; also undoes the outcome written
            // ahead when nothing ran.
            self.put(s.rec.clone());
        }
        for q in std::mem::take(&mut s.queue) {
            for (conn, id) in q.waiters {
                self.fail(conn, id, error.clone());
            }
        }
        for call in std::mem::take(&mut s.calls).into_values() {
            match call {
                Call::Initialize(st) | Call::New(st) | Call::Fresh(st) | Call::Load(st) => {
                    if let Some((conn, id)) = st.client {
                        self.fail(conn, id, error.clone());
                    }
                }
                Call::Forward { conn, id, .. } => self.fail(conn, id, error.clone()),
                Call::Prompt(_) | Call::Restore { .. } => {}
            }
        }
        s.link.stop(self.timers.stop_grace);
        self.logf(&format!("session {sid}: ended ({why})"));
        let ended = self.status(sid, None).unwrap_or_else(|| {
            json!({
                "sessionId": sid, "runtime": "unloaded", "activity": "idle",
                "attachments": 0, "background": false, "pendingInteractions": [], "queued": 0
            })
        });
        for conn in &s.clients {
            if self.opted(*conn).session {
                self.send(
                    *conn,
                    &Msg::notification(METHOD_STATUS_CHANGED, raw(&ended)),
                );
            }
        }
        self.touch();
    }

    // ----- agent messages -----

    fn agent_message(&mut self, sid: &str, msg: Msg) {
        match (&msg.id, msg.method.is_empty()) {
            (Some(id), true) => {
                let call = self
                    .live
                    .get_mut(sid)
                    .and_then(|s| s.calls.remove(&id_key(id)));
                if let Some(call) = call {
                    self.agent_answer(sid, call, msg.outcome());
                }
            }
            (Some(_), false) => self.agent_request(sid, msg),
            (None, _) => self.agent_notification(sid, msg),
        }
        self.settle(sid);
    }

    fn agent_answer(&mut self, sid: &str, call: Call, outcome: Result<Raw, RpcError>) {
        match call {
            Call::Prompt(task) => {
                if self
                    .live
                    .get(sid)
                    .and_then(|s| s.task.as_ref())
                    .is_some_and(|t| t.id == task)
                {
                    match outcome.as_ref().err().and_then(RpcError::reason).as_deref() {
                        Some(LOST_CONNECTION) => self.lost(sid, &Loss::Connection),
                        Some(LOST_AGENT) => self.lost(sid, &Loss::Exited(None)),
                        Some(LOST_UNSENT) => self.prompt_unsent(sid),
                        _ => self.finish_task(sid, outcome),
                    }
                }
            }
            Call::Forward {
                conn,
                id,
                method,
                params,
            } => {
                if let Ok(result) = &outcome {
                    self.track_setup(sid, conn, &method, &params, result);
                }
                let result = outcome.map(|result| {
                    if method == "session/set_config_option"
                        && !self.display(conn).boolean
                        && let Some(mut object) = decode::<Object>(Some(&result))
                    {
                        display::filter_setup(&mut object, self.display(conn));
                        return raw(&object);
                    }
                    result
                });
                self.send(conn, &Msg::answer(id, result));
            }
            Call::Restore { method, params } => match outcome {
                Ok(result) => {
                    self.track_setup(sid, 0, &method, &params, &result);
                    self.restore(sid);
                }
                Err(e)
                    if e.reason()
                        .is_some_and(|r| r == LOST_CONNECTION || r == LOST_UNSENT) =>
                {
                    self.recovery_failed(sid, e);
                }
                // The setting still differs, which `restore` reports.
                Err(_) => self.restore(sid),
            },
            Call::Initialize(start) => self.initialized(sid, start, outcome),
            Call::New(start) | Call::Fresh(start) | Call::Load(start) => {
                self.opened(sid, start, outcome);
            }
        }
    }

    /// Fails a start: the client gets the agent's refusal, the session ends.
    /// One the Host wanted to resume stays interrupted instead.
    fn start_failed(&mut self, sid: &str, start: Start, error: RpcError) {
        let error = self.sign_in_hint(sid, error);
        let Some((conn, id)) = start.client else {
            return self.recovery_failed(sid, error);
        };
        self.fail(conn, id, error);
        self.end(sid, "start failed");
    }

    fn initialized(&mut self, sid: &str, start: Start, outcome: Result<Raw, RpcError>) {
        let result = match outcome {
            Ok(result) => result,
            Err(error) => return self.start_failed(sid, start, error),
        };
        let v: Value = decode(Some(&result)).unwrap_or_default();
        let version = v
            .get("protocolVersion")
            .and_then(Value::as_i64)
            .unwrap_or(0);
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        if version != 1 {
            let why = format!(
                "{} answered initialize with protocol version {version}, Local Host speaks 1",
                s.agent.id
            );
            return self.start_failed(sid, start, RpcError::new(INTERNAL, why));
        }
        // Without a server nobody knows what the agent can do. Asking it
        // brings the real reason, or an answer from a server that is back.
        let loads = v.pointer("/agentCapabilities/loadSession") == Some(&json!(true))
            || v["_meta"][META_NOT_CONNECTED] == true;
        s.loads = loads;
        let mut params = json!({ "cwd": s.rec.workspace });
        let mut params_obj: Object = decode(Some(&raw(&params))).unwrap_or_default();
        params_obj.insert("mcpServers".into(), s.mcp_servers.clone());
        if !s.meta.is_empty() {
            params_obj.insert("_meta".into(), raw(&s.meta));
        }
        if !start.load || s.rec.outcome.is_empty() {
            // A session where no turn ever ran may have no history in the
            // harness (codex writes no rollout): start it afresh.
            let call = if start.load {
                Call::Fresh(start)
            } else {
                Call::New(start)
            };
            return s.call("session/new", raw(&params_obj), call);
        }
        if !loads {
            let mut why = format!("{} cannot load earlier sessions", s.agent.id);
            if start.client.is_none() {
                why += ". Start a new conversation to go on";
            }
            return self.start_failed(sid, start, ext_error("historyUnavailable", why));
        }
        params = json!(s.rec.native_id);
        params_obj.insert("sessionId".into(), raw(&params));
        s.call("session/load", raw(&params_obj), Call::Load(start));
    }

    fn opened(&mut self, sid: &str, start: Start, outcome: Result<Raw, RpcError>) {
        let result = match outcome {
            Ok(result) => result,
            Err(mut error) => {
                if let Some(s) = self.live.get(sid)
                    && start.load
                    && !s.rec.outcome.is_empty()
                    && error.code == NOT_FOUND
                    && s.agent.id.starts_with(crate::cloud::PREFIX)
                {
                    error.message = format!(
                        "{} found no history of this conversation: its transcript {} is \
                         neither on this computer nor in the cloud archive ({})",
                        s.agent.id, s.rec.native_id, error.message
                    );
                }
                return self.start_failed(sid, start, error);
            }
        };
        let mut object: Object = decode(Some(&result)).unwrap_or_default();
        let native = object
            .remove("sessionId")
            .and_then(|v| decode::<String>(Some(&v)));
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        let fresh = !start.load || s.rec.outcome.is_empty();
        if fresh {
            let Some(native) = native.filter(|n| !n.is_empty()) else {
                let why = format!("{} returned no session id", s.agent.id);
                return self.start_failed(sid, start, RpcError::new(INTERNAL, why));
            };
            s.rec.native_id = native;
            if start.load {
                s.rec.updated = Utc::now();
            }
        }
        // One of the agent's own program is taken in once it did open.
        if (fresh || self.index.get(sid).is_none())
            && let Err(e) = self.index.put(s.rec.clone())
        {
            let why = format!("session index: {e}");
            return self.start_failed(sid, start, RpcError::new(INTERNAL, why));
        }
        s.setup = object.clone();
        let Some((conn, id)) = start.client else {
            return self.restore(sid);
        };
        s.ready = true;
        if !start.load {
            object.insert("sessionId".into(), raw(&sid));
        } else {
            if s.keep_title && !self.conns.get(&conn).is_some_and(|c| c.opt_in.print) {
                let update = s.title_update();
                self.send(conn, &update);
            }
            self.announce(sid);
        }
        display::filter_setup(&mut object, self.display(conn));
        self.reply(conn, id, raw(&object));
    }

    /// Keeps the setup a joining client gets current, and tells the other
    /// clients of a change one of them made.
    fn track_setup(&mut self, sid: &str, conn: u64, method: &str, params: &Raw, result: &Raw) {
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        let asked: Value = decode(Some(params)).unwrap_or_default();
        let update = match method {
            "session/set_config_option" => {
                let options =
                    decode::<Value>(Some(result)).and_then(|v| v.get("configOptions").cloned());
                let Some(options) = options else {
                    return;
                };
                s.setup.insert("configOptions".into(), raw(&options));
                json!({ "sessionUpdate": "config_option_update", "configOptions": options })
            }
            "session/set_mode" => {
                let Some(mode) = asked.get("modeId").cloned() else {
                    return;
                };
                let mut modes: Value =
                    decode(s.setup.get("modes").map(|v| &**v)).unwrap_or_default();
                if !modes.is_object() {
                    return;
                }
                modes["currentModeId"] = mode.clone();
                s.setup.insert("modes".into(), raw(&modes));
                json!({ "sessionUpdate": "current_mode_update", "currentModeId": mode })
            }
            "session/set_model" => {
                // No update exists for a model: joining clients see it.
                let mut models: Value =
                    decode(s.setup.get("models").map(|v| &**v)).unwrap_or_default();
                if let (Some(model), true) = (asked.get("modelId"), models.is_object()) {
                    models["currentModelId"] = model.clone();
                    s.setup.insert("models".into(), raw(&models));
                }
                return;
            }
            _ => return,
        };
        if s.down.is_some() {
            return; // announced once all of them are back
        }
        let params = json!({ "sessionId": sid, "update": update });
        let notice = Msg::notification("session/update", raw(&params));
        self.broadcast(sid, Update::new(notice, &update), Some(conn));
    }

    fn broadcast(&mut self, sid: &str, update: Update, except: Option<u64>) {
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        for conn in &s.clients {
            if Some(*conn) != except
                && let Some(c) = self.conns.get(conn)
                && (!c.opt_in.print
                    || (except.is_none() && s.task.as_ref().and_then(|t| t.script) == Some(*conn)))
                && let Some(line) = update.for_viewer(c.display)
            {
                c.out.push(line);
            }
        }
        s.journal.push(update);
    }

    fn agent_request(&mut self, sid: &str, msg: Msg) {
        let Some(id) = msg.id.clone() else {
            return;
        };
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        if msg.method.starts_with("fs/") || msg.method.starts_with("terminal/") {
            let why = format!("{} is not offered by Local Host", msg.method);
            return s.to_agent(id, Err(RpcError::new(METHOD_NOT_FOUND, why)));
        }
        let p: Params = decode(msg.params.as_deref()).unwrap_or_default();
        if s.rec.native_id.is_empty() || p.session() != s.rec.native_id {
            return s.to_agent(id, Err(RpcError::new(INVALID_PARAMS, "unknown session")));
        }
        let permission = msg.method == "session/request_permission";
        let form = msg.method == "elicitation/create";
        if form
            && (!s.display.form
                || !s.ready
                || s.task.is_none()
                || !display::supported_form(&decode(msg.params.as_deref()).unwrap_or_default()))
        {
            return s.to_agent(id, Ok(display::cancel_form()));
        }
        let may_wait = s.task.is_some() && matches!(s.due, None | Some((_, Due::Reconnect)));
        if s.stopping() || s.clients.is_empty() && !may_wait {
            // Never approve due to absence (spec §13.4).
            let outcome = if permission {
                Ok(cancelled_outcome())
            } else if form {
                Ok(display::cancel_form())
            } else {
                Err(RpcError::new(INTERNAL, "no client is attached"))
            };
            return s.to_agent(id, outcome);
        }
        let options = permission.then(|| {
            let v: Value = decode(msg.params.as_deref()).unwrap_or_default();
            let offered = v.get("options").and_then(Value::as_array);
            offered
                .into_iter()
                .flatten()
                .filter_map(|o| o.get("optionId")?.as_str().map(String::from))
                .collect()
        });
        s.next_ask += 1;
        let n = s.next_ask;
        s.asks.insert(
            n,
            Ask {
                agent_id: id,
                method: msg.method.clone(),
                params: rewrite_params(msg.params.as_ref(), sid),
                options,
                sent: BTreeMap::new(),
                failed: None,
            },
        );
        let clients: Vec<_> = s.clients.iter().copied().collect();
        for conn in clients {
            self.reissue_asks(sid, conn);
        }
    }

    fn agent_notification(&mut self, sid: &str, mut msg: Msg) {
        if msg.method == CONNECTION {
            return self.connection(sid, &msg);
        }
        // Only the Host can publish Host activity and generation tokens.
        if msg.method.starts_with("_com.subagent/") {
            return;
        }
        if msg.method == "$/cancel_request" {
            let v: Value = decode(msg.params.as_deref()).unwrap_or_default();
            if let Some(request) = v.get("requestId") {
                let key = id_key(&raw(request));
                return self.close_asks(sid, Some(&key));
            }
            return;
        }
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        let mut v: Value = decode(msg.params.as_deref()).unwrap_or_default();
        let native = v
            .get("sessionId")
            .and_then(Value::as_str)
            .unwrap_or_default();
        if native.is_empty() || native != s.rec.native_id {
            return;
        }
        let update = &v["update"];
        let kind = update.get("sessionUpdate").and_then(Value::as_str);
        // Clients have the history already; a resumed agent replays it.
        let quiet = s.down.is_some() && kind != Some("available_commands_update");
        if quiet && !matches!(kind, Some("current_mode_update" | "config_option_update")) {
            return;
        }
        if let Some(task) = &mut s.task {
            task.tools.track(update);
        }
        match update.get("sessionUpdate").and_then(Value::as_str) {
            Some("user_message_chunk") if msg.method == "session/update" => {
                if let Some(task) = &mut s.task
                    && let Some(expected) = task.echoes.pop_front()
                {
                    if expected == block_digest(&update["content"]) {
                        // A plain ACP sender didn't get the Host's echo.
                        // It should still get any echo its own agent sent.
                        if let Some(&(sender, _)) = task.waiters.first()
                            && s.clients.contains(&sender)
                            && !self.opted(sender).session
                        {
                            let params = rewrite_params(msg.params.as_ref(), sid);
                            self.send(sender, &Msg::notification(&msg.method, params));
                        }
                        return;
                    }
                    task.echoes.clear();
                }
            }
            Some("session_info_update") => {
                let private = update
                    .get("title")
                    .and_then(Value::as_str)
                    .is_some_and(sub_wire::privacy::likely_secret);
                if (s.keep_title || private) && update.get("title").is_some() {
                    v["update"]["title"] = json!(s.rec.title);
                    msg.params = Some(raw(&v));
                } else if let (Some(title), true) =
                    (update.get("title").and_then(Value::as_str), s.ready)
                {
                    s.rec.title = title.into();
                    s.rec.updated = Utc::now();
                    let mut rec = s.rec.clone();
                    if s.task.is_some() {
                        rec.outcome = "interrupted".into();
                    }
                    self.put(rec);
                }
            }
            Some("current_mode_update") => {
                if let Some(mode) = update.get("currentModeId") {
                    let mut modes: Value =
                        decode(s.setup.get("modes").map(|v| &**v)).unwrap_or_default();
                    if modes.is_object() {
                        modes["currentModeId"] = mode.clone();
                        s.setup.insert("modes".into(), raw(&modes));
                    }
                }
            }
            Some("config_option_update") => {
                if let Some(options) = update.get("configOptions") {
                    s.setup.insert("configOptions".into(), raw(options));
                }
            }
            _ => {}
        }
        if quiet {
            return;
        }
        let notice = Msg::notification(&msg.method, rewrite_params(msg.params.as_ref(), sid));
        if msg.method == "session/update" {
            self.broadcast(sid, Update::new(notice, &v["update"]), None);
        } else if let Some(s) = self.live.get(sid) {
            let line: Arc<[u8]> = notice.encode().into();
            for conn in &s.clients {
                if !self.opted(*conn).print {
                    self.send_line(*conn, &line);
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn prompt_title_is_the_first_line_shortened() {
        let params = raw(&json!({ "prompt": [
            { "type": "image", "data": "" },
            { "type": "text", "text": format!("  {}\nmore", "x".repeat(100)) },
        ] }));
        let title = prompt_title(&params);
        assert_eq!(title.chars().count(), 80);
        assert!(title.ends_with('…'));
        assert_eq!(prompt_title(&raw(&json!({ "prompt": [] }))), "");
    }

    #[test]
    fn host_private_meta_never_reaches_the_agent() {
        let params = raw(
            &json!({ "sessionId": "s_1", "_meta": { "com.subagent/operationId": "x", "other": 1 } }),
        );
        let out: Value = decode(Some(&rewrite_params(Some(&params), "native"))).unwrap();
        assert_eq!(
            out,
            json!({ "sessionId": "native", "_meta": { "other": 1 } })
        );
        let only: Value = decode(Some(&rewrite_params(
            Some(&raw(&json!({ "_meta": { "com.subagent/agentId": "x" } }))),
            "n",
        )))
        .unwrap();
        assert_eq!(only, json!({}));
    }
}
