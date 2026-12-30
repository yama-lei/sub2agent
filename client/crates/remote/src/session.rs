//! A session on the server, over as many connections as it takes.

use std::collections::{HashMap, VecDeque};
use std::path::PathBuf;
use std::pin::pin;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::time::Duration;

use serde::Serialize;
use sub_wire::Base64;
use sub_wire::config::ClientConfig;
use sub_wire::crypto::random_hex;
use sub_wire::json::RawJson;
use sub_wire::proto::{
    self, AcpMsgPayload, ClipRespPayload, ClosePayload, Envelope, FileStagePayload, FrameType,
    HelloPayload, Mode, Payload, PtyDataPayload, PtyResizePayload, WelcomePayload,
};
use tokio::sync::{Mutex as AsyncMutex, Notify, mpsc, oneshot};
use tokio::time::{Instant, sleep, sleep_until, timeout};
use tokio_util::sync::{CancellationToken, DropGuard};
use url::Url;

use crate::address::session_url;
use crate::dial::{Network, dial};
use crate::error::{Error, plain};
use crate::hints::check_configured;
use crate::link::{Dead, Link, Reader, frame};
use crate::mcp::{self, Replies};
use crate::outbox::{Cancelled, Outbox};
use crate::tools::Tools;
use crate::transcripts::{self, Mirror};

/// How long to keep trying after a lost connection. The server keeps a
/// detached session for its `idle_hibernate`, 8 minutes by default.
const RECONNECT_WINDOW: Duration = Duration::from_secs(10 * 60);
const LONGEST_WAIT: Duration = Duration::from_secs(5);
/// Offered in the first hello and granted in the welcome: a lost ACP
/// connection may be replaced. The next hello proves with the ID of the tool
/// registration that it comes from the same worker.
const REATTACH: &str = "acp_reattach";
/// How long a turn goes on without a connection, unless the server says.
const OFFLINE_CANCEL: Duration = Duration::from_secs(2 * 60);
/// Between two attempts after that, unless someone asks for one.
const SLOW_RETRY: Duration = Duration::from_secs(30);
/// One attempt. A network that comes back does not revive an old one.
const ATTEMPT: Duration = Duration::from_secs(20);
/// Reattaching this often without any progress will not help.
const MAX_FUTILE: u32 = 20;
const OFFLINE_TOOL: &str =
    "stopped: the connection to the server was lost for too long; the tool may have run in part";
const CANCELLED_TOOL: &str = "stopped by the user; the tool may have run in part";
/// Starting an agent may take the server this long, beyond the keepalive.
const WELCOME_WAIT: Duration = Duration::from_secs(30);
/// Tells the server that we wait in its queue for a free account: it pings
/// us meanwhile, for up to 4 minutes.
const QUEUE: &str = "queue";
const QUEUE_WAIT: Duration = Duration::from_secs(4 * 60);
const STAGE_WAIT: Duration = Duration::from_secs(15);
/// The largest file or clipboard content sent: the server closes a
/// connection that sends a frame over 32 MiB, and base64 adds a third.
const MAX_STAGED: usize = 20 << 20;
/// How long the server may take to end a session we closed.
const CLOSE_WAIT: Duration = Duration::from_secs(2);
const WAITING_EVENTS: usize = 256;

/// What to open. Start from [`Options::new`].
#[derive(Clone)]
pub struct Options {
    pub agent: String,
    /// The local workspace, an absolute path: what the tools may touch.
    pub cwd: PathBuf,
    /// The user's home folder; holds the transcripts.
    pub home: Option<PathBuf>,
    /// Empty: the agent's own choice.
    pub model: String,
    /// A vendor session to go on with.
    pub resume_id: String,
    /// Take the session over from another client.
    pub steal: bool,
    /// A server session of the same user that ends first, to make room.
    pub replaces: String,
    /// The terminal's columns and rows. `None` opens an ACP session, which
    /// has no terminal.
    pub size: Option<(u16, u16)>,
    /// The config file that error messages name.
    pub config_path: Option<PathBuf>,
    pub network: Network,
    /// Notified while the server has no free account and lets us wait.
    pub queued: Option<Arc<Notify>>,
}

impl Options {
    /// With the home folder and the network settings of the environment, and
    /// a terminal of 120 by 40.
    pub fn new(agent: impl Into<String>, cwd: impl Into<PathBuf>) -> Self {
        Options {
            agent: agent.into(),
            cwd: cwd.into(),
            home: std::env::home_dir(),
            model: String::new(),
            resume_id: String::new(),
            steal: false,
            replaces: String::new(),
            size: Some((120, 40)),
            config_path: None,
            network: Network::from_env(),
            queued: None,
        }
    }
}

/// What the owner of a session has to handle, in order.
#[derive(Debug)]
pub enum Event {
    /// Bytes for the terminal, exactly as the agent wrote them: untrusted.
    Output(Vec<u8>),
    /// A JSON-RPC message from the agent: untrusted and not yet filtered.
    Acp(RawJson),
    /// The agent wants the clipboard: answer with
    /// [`Session::answer_clipboard`].
    Clipboard { req_id: String, types: Vec<String> },
    /// The connection broke and is being restored. Keys are refused until
    /// [`Event::Reconnected`]; [`Session::give_up`] stops trying.
    Lost,
    /// Back in the same session; missed output follows. The agent is asked
    /// to redraw. With `gap` some of the output is gone for good.
    Reconnected { gap: bool },
    /// Only for ACP: the connection is gone for so long that the turn was
    /// cancelled on both ends. Names the requests that were never sent, and
    /// the prompts whose turn was cancelled.
    Stopped {
        unsent: Vec<String>,
        open: Vec<String>,
    },
    /// One line the user should know. Print it when the terminal is free.
    Notice(String),
    /// The server reports a failure; the session may still go on.
    ServerError { code: String, message: String },
    /// Always the last event.
    Ended(End),
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum End {
    /// The agent's process ended.
    Exited { code: i64, reason: String },
    /// After [`Session::close`].
    Closed,
    /// The connection is gone and the session may still run; says why.
    Lost(String),
}

/// There is no connection right now, so this was not sent and will not be.
#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
#[error("not connected")]
pub struct NotSent;

impl From<Dead> for NotSent {
    fn from(_: Dead) -> Self {
        NotSent
    }
}

/// The sending half. Clones share the session.
#[derive(Clone)]
pub struct Session(Arc<Shared>);

/// The receiving half. Dropping it ends the connection.
pub struct Events(mpsc::Receiver<Event>);

impl Events {
    /// `None` only after [`Event::Ended`]. Output waits while nobody asks,
    /// so call this all the time.
    pub async fn next(&mut self) -> Option<Event> {
        self.0.recv().await
    }
}

struct Shared {
    id: String,
    link: Mutex<Option<Arc<Link>>>,
    size: Mutex<Option<(u16, u16)>>,
    /// Replies that could not be sent, for the next connection. Held while
    /// one is sent: a reply must not slip in behind the flush and stay.
    outbox: AsyncMutex<VecDeque<String>>,
    /// The ACP messages of a session that can be reattached.
    acp: Option<Arc<Outbox>>,
    /// The agent got all it needs to start; before, nothing can go on.
    ready: AtomicBool,
    retry_now: Notify,
    stop_tools: Notify,
    staging: Mutex<HashMap<String, oneshot::Sender<String>>>,
    give_up: Notify,
    closing: CancellationToken,
}

fn lock<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    m.lock().unwrap_or_else(PoisonError::into_inner)
}

impl Session {
    /// The server's name for this session.
    pub fn id(&self) -> &str {
        &self.0.id
    }

    /// Keys typed. Refused while the connection is down, and never sent
    /// later: the screen they were meant for has changed by then.
    pub async fn send_input(&self, bytes: &[u8]) -> Result<(), NotSent> {
        let data_b64 = Base64::encode(bytes);
        self.0
            .send(FrameType::PtyIn, "", &PtyDataPayload { data_b64 })
            .await
    }

    /// The terminal's new size. Remembered when the connection is down.
    pub async fn resize(&self, cols: u16, rows: u16) {
        *lock(&self.0.size) = Some((cols, rows));
        let _ = self.0.send_size(cols, rows).await;
    }

    /// One JSON-RPC message for the agent.
    pub async fn send_acp(&self, raw: RawJson) -> Result<(), NotSent> {
        self.send_request(raw, None, None).await
    }

    /// The same for a request `key`; for a prompt with its session. If the
    /// session can be reattached, `Ok` means that it will be sent.
    pub(crate) async fn send_request(
        &self,
        jsonrpc_raw: RawJson,
        key: Option<String>,
        prompt: Option<String>,
    ) -> Result<(), NotSent> {
        if let Some(outbox) = &self.0.acp {
            let posted = outbox.post(jsonrpc_raw, key, prompt);
            return if posted { Ok(()) } else { Err(NotSent) };
        }
        self.0
            .send(FrameType::AcpMsg, "", &AcpMsgPayload { jsonrpc_raw })
            .await
    }

    /// The agent answered a request.
    pub(crate) fn answered(&self, key: &str) {
        if let Some(outbox) = &self.0.acp {
            outbox.answered(key);
        }
    }

    /// Stops a turn while there is no connection. `false`: there is one, so
    /// send the cancel. Otherwise the request, if it never left.
    pub(crate) fn cancel_offline(&self, session: &str) -> (bool, Option<String>) {
        match self.0.acp.as_ref().map(|o| o.cancel(session)) {
            None | Some(Cancelled::Send) => (false, None),
            Some(Cancelled::Unsent(key)) => (true, Some(key)),
            Some(Cancelled::Waits { alone }) => {
                if alone {
                    self.0.stop_tools.notify_one();
                }
                (true, None)
            }
        }
    }

    /// The requests that surely never reached the agent.
    pub(crate) fn unsent(&self) -> Vec<String> {
        self.0.acp.as_ref().map(|o| o.unsent()).unwrap_or_default()
    }

    /// The agent ended while there was no connection.
    pub(crate) fn agent_gone(&self) -> bool {
        self.0.acp.as_ref().is_some_and(|o| o.ended())
    }

    /// Someone waits: try to reconnect without delay.
    pub fn retry_now(&self) {
        // Kept for the next loss otherwise, where it does no harm.
        if self.0.link().is_none() {
            self.0.retry_now.notify_one();
        }
    }

    /// Answers [`Event::Clipboard`]; no data means an empty clipboard. Kept
    /// for the next connection when this one is down.
    pub async fn answer_clipboard(&self, req_id: &str, mime_type: &str, data: &[u8]) {
        // Too much content counts as none, as in Go.
        let (mime_type, data) = if data.len() > MAX_STAGED {
            ("", &[][..])
        } else {
            (mime_type, data)
        };
        let answer = ClipRespPayload {
            data_b64: Base64::encode(data),
            empty: data.is_empty(),
            mime_type: mime_type.into(),
            req_id: req_id.into(),
        };
        self.0.reply(FrameType::ClipResp, req_id, &answer).await;
    }

    /// Puts a file where the remote agent can read it and returns its path
    /// there. Do not wait for it in the loop that reads [`Events`].
    pub async fn stage_file(&self, filename: &str, bytes: &[u8]) -> Result<String, String> {
        if bytes.len() > MAX_STAGED {
            return Err(format!("the file is over {} MB", MAX_STAGED >> 20));
        }
        let req_id = random_hex::<8>().map_err(|e| e.to_string())?;
        let (done, staged) = oneshot::channel();
        lock(&self.0.staging).insert(req_id.clone(), done);
        let file = FileStagePayload {
            data_b64: Base64::encode(bytes),
            filename: filename.into(),
            req_id: req_id.clone(),
        };
        let answer = async {
            let sent = self.0.send(FrameType::FileStage, &req_id, &file).await;
            sent.map_err(|e| e.to_string())?;
            match timeout(STAGE_WAIT, staged).await {
                Ok(Ok(path)) => Ok(path),
                _ => Err("file stage timeout".into()),
            }
        };
        let answer = answer.await;
        lock(&self.0.staging).remove(&req_id);
        answer
    }

    /// Stops reconnecting; does nothing while connected.
    pub fn give_up(&self) {
        self.0.give_up.notify_waiters();
    }

    /// Ends the session and the agent with it. Read on to [`Event::Ended`],
    /// or the server may not hear of it.
    pub async fn close(&self, reason: &str) {
        let close = ClosePayload {
            exit_code: None,
            reason: reason.into(),
        };
        // Stop admitting work before another thread can receive the
        // server's next frame, even if writing this one blocks.
        self.0.closing.cancel();
        if let Some(outbox) = &self.0.acp {
            let written = async {
                while !outbox.idle() {
                    sleep(Duration::from_millis(5)).await;
                }
            };
            let _ = timeout(CLOSE_WAIT / 2, written).await;
        }
        let _ = self.0.send(FrameType::Close, "", &close).await;
    }
}

impl Shared {
    fn link(&self) -> Option<Arc<Link>> {
        lock(&self.link).clone()
    }

    async fn send<T: Serialize>(
        &self,
        kind: FrameType,
        id: &str,
        payload: &T,
    ) -> Result<(), NotSent> {
        let link = self.link().ok_or(NotSent)?;
        let text = frame(kind, id, payload).map_err(|_| NotSent)?;
        Ok(link.send(text).await?)
    }

    async fn send_size(&self, cols: u16, rows: u16) -> Result<(), NotSent> {
        self.send(FrameType::PtyResize, "", &PtyResizePayload { cols, rows })
            .await
    }

    /// Sends what the agent waits for, if need be over the next connection.
    /// Only what surely was not sent goes there.
    async fn reply<T: Serialize>(&self, kind: FrameType, id: &str, payload: &T) {
        let Ok(text) = frame(kind, id, payload) else {
            return;
        };
        let mut outbox = self.outbox.lock().await;
        let sent = match self.link() {
            Some(link) => link.send_reply(text.clone()).await.is_ok(),
            None => false,
        };
        if !sent {
            outbox.push_back(text);
        }
    }

    async fn flush(&self, link: &Link) {
        let mut outbox = self.outbox.lock().await;
        while let Some(text) = outbox.front() {
            if link.send_reply(text.clone()).await.is_err() {
                return;
            }
            outbox.pop_front();
        }
    }
}

/// Opens a session. When it returns, the agent has the local tools and the
/// project's files, and both halves are ready.
pub async fn connect(config: &ClientConfig, options: Options) -> Result<(Session, Events), Error> {
    let config_path = options.config_path.as_deref();
    check_configured(config, config_path)?;
    check_options(&options)?;
    let url = session_url(&config.server)?;
    let every = config.keepalive_interval();

    // Reading the project and the transcripts may take a while.
    let prepared = {
        let (config, options) = (config.clone(), options.clone());
        tokio::task::spawn_blocking(move || {
            let tools = Tools::new(&config, &options)?;
            let project = tools.project(&config, &options.agent);
            let transcripts = transcripts::hello(&config, &options);
            Ok::<_, Error>((tools, project, transcripts))
        })
    };
    let (tools, project, transcripts) = prepared
        .await
        .map_err(|e| Error::Setup(format!("reading the project: {e}")))??;

    let (cols, rows) = options.size.unwrap_or_default();
    let dialer = Dialer {
        config: config.clone(),
        url,
        every,
        hello: HelloPayload {
            agent: options.agent.clone(),
            model: options.model.clone(),
            mode: match options.size {
                Some(_) => Mode::Pty,
                None => Mode::Acp,
            },
            tool_profile: tools.profile().into(),
            env_meta: {
                let mut meta = std::collections::BTreeMap::from([(QUEUE.into(), "1".into())]);
                if options.size.is_none() {
                    meta.insert(mcp::LANE.into(), mcp::REVISION.into());
                    meta.insert(REATTACH.into(), "1".into());
                }
                meta
            },
            cols,
            rows,
            cwd: options.cwd.to_str().unwrap_or_default().into(),
            os: go_os().into(),
            shell: if cfg!(windows) { "powershell" } else { "bash" }.into(),
            resume_id: options.resume_id.clone(),
            steal: options.steal,
            replaces: options.replaces.clone(),
            transcripts,
            ..HelloPayload::default()
        },
        options,
    };
    let (link, mut reader, welcome) = dialer.open(&dialer.hello).await?;
    let negotiated = mcp::negotiated(&welcome, &dialer.hello.agent, dialer.options.size.is_none())?;
    // Complete registration before any editor traffic or uploads,
    // keeping discovery out of both the transcript and vendor ACP.
    let (bundle, project_error) = match project {
        Ok(bundle) => (bundle, None),
        Err(error) => (Default::default(), Some(error)),
    };
    link.send(frame(FrameType::SyncBundle, "", &bundle)?)
        .await
        .map_err(|_| Error::Broken("project sync failed".into()))?;
    let provider = if negotiated {
        Some(mcp::Provider::register(&link, &mut reader, &tools).await?)
    } else {
        None
    };

    let reattach = negotiated && welcome.capabilities.iter().any(|c| c == REATTACH);
    let acp = reattach.then(|| Arc::new(Outbox::default()));
    let running = CancellationToken::new();
    if let Some(outbox) = &acp {
        outbox.attach(&link, 0, false);
        tokio::spawn(outbox.clone().pump(running.clone()));
    }
    let offline_cancel = match u64::try_from(welcome.offline_cancel_ms) {
        Ok(ms @ 1..) => Duration::from_millis(ms).min(RECONNECT_WINDOW),
        _ => OFFLINE_CANCEL,
    };
    let shared = Arc::new(Shared {
        id: welcome.session_id.clone(),
        link: Mutex::new(Some(link.clone())),
        size: Mutex::new(dialer.options.size),
        outbox: AsyncMutex::default(),
        acp,
        ready: AtomicBool::new(false),
        retry_now: Notify::new(),
        stop_tools: Notify::new(),
        staging: Mutex::default(),
        give_up: Notify::new(),
        closing: CancellationToken::new(),
    });
    let gzip = welcome.transcripts.as_ref().is_some_and(|t| t.gzip);
    let mirror = Arc::new(Mirror::new(config, &dialer.options, gzip));
    let tools = Arc::new(tools);
    let (events, receiver) = mpsc::channel(WAITING_EVENTS);
    let driver = Driver {
        dialer,
        shared: shared.clone(),
        tools: tools.clone(),
        mirror: mirror.clone(),
        events: events.clone(),
        last_seq: 0,
        mirror_refused: false,
        provider,
        offline_cancel,
        futile: 0,
        running: running.drop_guard(),
    };
    // From here on frames are read, so a long upload cannot look like a dead
    // connection.
    tokio::spawn(driver.run(link.clone(), reader));

    // The server waits for these before it starts the agent. When the
    // connection breaks here, the driver tells.
    let notice = |text: String| events.send(Event::Notice(text));
    if let Some(e) = project_error {
        let _ = notice(format!("project files were not synced: {e}")).await;
    }
    if !negotiated {
        let _ = shared
            .send(FrameType::McpToolsSync, "", &tools.list())
            .await;
    }
    if let Some(welcome) = welcome.transcripts
        && let Some(text) = mirror.answer(welcome, &link).await
    {
        let _ = notice(text).await;
    }
    if !link.is_dead() {
        shared.ready.store(true, Ordering::Release);
    }
    Ok((Session(shared), Events(receiver)))
}

fn check_options(options: &Options) -> Result<(), Error> {
    let setup = |e: &dyn std::fmt::Display| Error::Setup(e.to_string());
    proto::valid_agent_name(&options.agent).map_err(|e| setup(&e))?;
    if !options.model.is_empty() {
        proto::valid_model(&options.model).map_err(|e| setup(&e))?;
    }
    if !options.resume_id.is_empty() {
        proto::valid_session_id(&options.resume_id).map_err(|e| setup(&format!("resume: {e}")))?;
    }
    if !options.replaces.is_empty() {
        proto::valid_session_id(&options.replaces).map_err(|e| setup(&format!("replaces: {e}")))?;
    }
    let cwd = options.cwd.to_str();
    let cwd = cwd.ok_or_else(|| setup(&"the workspace's path is not valid Unicode"))?;
    proto::valid_client_path(cwd).map_err(|e| setup(&e))
}

/// The system as Go names it.
fn go_os() -> &'static str {
    match std::env::consts::OS {
        "macos" => "darwin",
        os => os,
    }
}

struct Dialer {
    config: ClientConfig,
    options: Options,
    url: Url,
    every: Duration,
    hello: HelloPayload,
}

impl Dialer {
    /// One connection, up to the server's welcome.
    async fn open(
        &self,
        hello: &HelloPayload,
    ) -> Result<(Arc<Link>, Reader, WelcomePayload), Error> {
        let limit = self.every * 3;
        let config_path = self.options.config_path.as_deref();
        let token = &self.config.token;
        let socket = dial(&self.options.network, &self.url, token, limit, config_path).await?;
        let (link, mut reader) = Link::new(socket, self.every);
        let broken = |e: String| Error::Broken(format!("read welcome: {}", plain(&e)));
        link.send(frame(FrameType::Hello, "", hello)?)
            .await
            .map_err(|Dead| broken("the connection broke".into()))?;
        // Before its welcome the server pings only a client that waits for
        // an account.
        reader.pinged.clone_from(&self.options.queued);
        // The agent may take longer to start than a quiet connection lives.
        let bytes = timeout(
            QUEUE_WAIT + WELCOME_WAIT + limit,
            reader.next_within(WELCOME_WAIT + limit),
        )
        .await
        .unwrap_or_else(|_| Err("timed out".into()))
        .map_err(broken)?;
        reader.pinged = None;
        let envelope = Envelope::from_slice(&bytes).map_err(|e| broken(e.to_string()))?;
        match envelope.open() {
            Ok(Payload::Welcome(welcome)) => {
                proto::valid_session_id(&welcome.session_id).map_err(|e| broken(e.to_string()))?;
                Ok((link, reader, welcome))
            }
            Ok(Payload::Error(e)) => Err(Error::Rejected {
                code: plain(&e.code),
                message: plain(&e.message),
            }),
            Ok(other) => Err(broken(format!("got a {} frame", other.kind()))),
            Err(e) => Err(broken(e.to_string())),
        }
    }
}

struct Driver {
    dialer: Dialer,
    shared: Arc<Shared>,
    tools: Arc<Tools>,
    mirror: Arc<Mirror>,
    events: mpsc::Sender<Event>,
    /// The highest server frame handled. A reconnect asks for what follows
    /// it, and a frame up to it was seen already: no tool call runs twice.
    last_seq: u64,
    mirror_refused: bool,
    provider: Option<mcp::Provider>,
    offline_cancel: Duration,
    /// How often it was reattached since anything got through.
    futile: u32,
    /// Ends the outbox's task.
    running: DropGuard,
}

/// Why one connection's reading stopped.
enum Stop {
    Ended(End),
    Broken(String),
}

impl Driver {
    async fn run(mut self, mut link: Arc<Link>, mut reader: Reader) {
        let end = loop {
            let stop = self.read(&mut reader).await;
            *lock(&self.shared.link) = None;
            link.kill();
            if let Some(outbox) = self.shared.acp.clone()
                && matches!(stop, Stop::Broken(_))
                && self.shared.ready.load(Ordering::Acquire)
                && self.futile < MAX_FUTILE
            {
                outbox.detach();
                match self.reattach(&outbox).await {
                    Ok((new_link, new_reader)) => {
                        (link, reader) = (new_link, new_reader);
                        continue;
                    }
                    Err(end) => {
                        if let Some(mut provider) = self.provider.take() {
                            provider.shutdown().await;
                        }
                        self.tell_unproven(outbox.unproven()).await;
                        break end;
                    }
                }
            }
            // Stop work before posting notices that may wait for a reader.
            if let Some(mut provider) = self.provider.take() {
                provider.shutdown().await;
            }
            let why = match stop {
                Stop::Ended(end) => break end,
                Stop::Broken(why) => plain(&why),
            };
            self.tell_unproven(link.unproven()).await;
            if self.dialer.options.size.is_none() {
                break End::Lost(format!("connection lost: {why}"));
            }
            match self.reconnect().await {
                Ok((new_link, new_reader)) => (link, reader) = (new_link, new_reader),
                Err(end) => break end,
            }
        };
        drop(reader);
        drop(self.running);
        self.tools.stop().await;
        let _ = self.events.send(Event::Ended(end)).await;
    }

    async fn tell(&self, event: Event) {
        // An error means nobody listens any more; `read` notices.
        let _ = self.events.send(event).await;
    }

    async fn tell_unproven(&self, count: usize) {
        if count > 0 {
            let results = if count == 1 { "result" } else { "results" };
            self.tell(Event::Notice(format!(
                "the connection broke before the server confirmed {count} tool {results}; \
                 it is unknown whether the agent got them, and they are not sent again"
            )))
            .await;
        }
    }

    async fn read(&mut self, reader: &mut Reader) -> Stop {
        let closing = self.shared.closing.clone();
        let events = self.events.clone();
        // Closing waits a little for the server to end the session itself.
        let mut closed = pin!(async {
            closing.cancelled().await;
            sleep(CLOSE_WAIT).await;
        });
        loop {
            let bytes = tokio::select! {
                () = &mut closed => return Stop::Ended(End::Closed),
                () = events.closed() => return Stop::Ended(End::Closed),
                bytes = reader.next() => bytes,
            };
            let bytes = match bytes {
                Ok(bytes) => bytes,
                Err(_) if closing.is_cancelled() => return Stop::Ended(End::Closed),
                Err(why) => return Stop::Broken(why),
            };
            let Ok(envelope) = Envelope::from_slice(&bytes) else {
                continue;
            };
            if envelope.seq != 0 {
                if envelope.seq <= self.last_seq {
                    continue;
                }
                self.last_seq = envelope.seq;
                self.futile = 0;
            }
            if envelope.kind == FrameType::Ack {
                if let Some(outbox) = &self.shared.acp {
                    outbox.confirm(envelope.ack);
                    self.futile = 0;
                }
                continue;
            }
            let provider_message = envelope.kind == FrameType::AcpMsg && envelope.id == mcp::LANE;
            if (provider_message || envelope.kind == FrameType::McpCall)
                && (closing.is_cancelled() || events.is_closed())
            {
                return Stop::Ended(End::Closed);
            }
            if provider_message {
                if self.shared.acp.as_ref().is_some_and(|o| o.ended()) {
                    continue; // nobody is left to use the result
                }
                let (Some(provider), Some(link)) = (&mut self.provider, self.shared.link()) else {
                    return Stop::Broken("unnegotiated ACP tool message".into());
                };
                let replies = match &self.shared.acp {
                    Some(outbox) => Replies::Outbox(outbox.clone()),
                    None => Replies::Link(link),
                };
                if let Err(why) = provider
                    .receive(&bytes, envelope.seq, &replies, &self.tools)
                    .await
                {
                    return Stop::Broken(why.into());
                }
                continue;
            }
            if self.provider.is_some()
                && matches!(envelope.kind, FrameType::McpCall | FrameType::McpCancel)
            {
                return Stop::Broken(
                    "unexpected legacy tool request after ACP registration".into(),
                );
            }
            // A frame of a newer server is skipped, as is a broken one.
            if let Ok(payload) = envelope.open()
                && let Some(end) = self.handle(payload).await
            {
                return Stop::Ended(end);
            }
        }
    }

    async fn handle(&mut self, payload: Payload) -> Option<End> {
        match payload {
            Payload::PtyOut(p) => {
                if let Ok(data) = p.data_b64.decode() {
                    self.tell(Event::Output(data)).await;
                }
            }
            Payload::AcpMsg(p) => self.tell(Event::Acp(p.jsonrpc_raw)).await,
            Payload::McpCall(call) => {
                let (tools, shared) = (self.tools.clone(), self.shared.clone());
                tokio::spawn(async move {
                    let result = tools.run(call).await;
                    let id = result.call_id.clone();
                    shared.reply(FrameType::McpResult, &id, &result).await;
                });
            }
            Payload::ClipReq(p) => {
                let (req_id, types) = (p.req_id, p.mime_types);
                self.tell(Event::Clipboard { req_id, types }).await;
            }
            Payload::FileStaged(p) => {
                let waiting = lock(&self.shared.staging).remove(&p.req_id);
                if let Some(waiting) = waiting {
                    let _ = waiting.send(p.remote_path);
                }
            }
            Payload::TranscriptSync(p) => {
                if let Err(e) = self.mirror.append(p).await
                    && !std::mem::replace(&mut self.mirror_refused, true)
                {
                    let text = format!("transcript mirror refused a server frame: {}", plain(&e));
                    self.tell(Event::Notice(text)).await;
                }
            }
            Payload::Error(e) => {
                let (code, message) = (plain(&e.code), plain(&e.message));
                self.tell(Event::ServerError { code, message }).await;
            }
            Payload::Close(p) => {
                return Some(End::Exited {
                    code: p.exit_code.unwrap_or(0),
                    reason: plain(&p.reason),
                });
            }
            _ => {}
        }
        None
    }

    /// Goes back to the same agent. Until then its tools run on and what is
    /// posted waits; after `offline_cancel` the turn is over.
    async fn reattach(&mut self, outbox: &Outbox) -> Result<(Arc<Link>, Reader), End> {
        self.futile += 1;
        let (shared, events) = (self.shared.clone(), self.events.clone());
        self.tell(Event::Lost).await;
        let lost = Instant::now();
        let mut stopped = false;
        let (link, reader, welcome) = {
            let mut opened = pin!(self.redial(lost));
            loop {
                tokio::select! {
                    opened = &mut opened => break opened.map_err(End::Lost)?,
                    () = shared.closing.cancelled() => return Err(End::Closed),
                    () = events.closed() => return Err(End::Closed),
                    () = shared.stop_tools.notified() => self.stop_tools(CANCELLED_TOOL),
                    () = sleep_until(lost + self.offline_cancel), if !stopped => {
                        stopped = true;
                        self.stop_turns(outbox).await;
                    }
                }
            }
        };
        if welcome.cancelled && !stopped {
            // The server noticed the loss first.
            self.stop_turns(outbox).await;
        }
        if welcome.ended {
            self.stop_tools(OFFLINE_TOOL);
        }
        if !outbox.attach(&link, welcome.last_client_seq, welcome.ended) {
            return Err(End::Lost("the server confirmed what was never sent".into()));
        }
        *lock(&shared.link) = Some(link.clone());
        if !welcome.ended {
            self.tell(Event::Reconnected { gap: false }).await;
        }
        Ok((link, reader))
    }

    fn stop_tools(&self, why: &'static str) {
        if let Some(provider) = &self.provider {
            provider.stop(why);
        }
    }

    async fn stop_turns(&self, outbox: &Outbox) {
        self.stop_tools(OFFLINE_TOOL);
        let (unsent, open) = outbox.stop();
        self.tell(Event::Stopped { unsent, open }).await;
    }

    async fn redial(&self, lost: Instant) -> Result<(Arc<Link>, Reader, WelcomePayload), String> {
        let proof = self.provider.as_ref().map(|p| p.id().to_string());
        let hello = HelloPayload {
            session_id: self.shared.id.clone(),
            last_server_seq: self.last_seq,
            steal: true,
            env_meta: [(REATTACH.into(), proof.unwrap_or_default())].into(),
            replaces: String::new(),
            resume_id: String::new(),
            transcripts: None,
            ..self.dialer.hello.clone()
        };
        let mut wait = (self.dialer.every / 4).min(Duration::from_millis(500));
        // One that breaks again and again must not be tried in a hurry.
        let mut hurry = self.futile <= 1;
        loop {
            if hurry {
                let opened = timeout(ATTEMPT, self.dialer.open(&hello)).await;
                let why = match opened {
                    Err(_) => "timed out".to_string(),
                    Ok(Ok((_, _, w))) if !w.resumed || w.session_id != self.shared.id => {
                        return Err("the server answered with another session".into());
                    }
                    Ok(Ok(opened)) => return Ok(opened),
                    Ok(Err(Error::Rejected { code, message })) if code != "busy" => {
                        return Err(format!(
                            "session ended while disconnected ({code}): {message}"
                        ));
                    }
                    // The key is no longer good.
                    Ok(Err(
                        e @ Error::Dial {
                            status: Some(401 | 403),
                            ..
                        },
                    )) => return Err(e.to_string()),
                    Ok(Err(e)) => e.to_string(),
                };
                if lost.elapsed() > RECONNECT_WINDOW {
                    return Err(format!("could not reconnect within 10m0s: {why}"));
                }
            }
            hurry = true;
            let wanted = self.shared.acp.as_ref().is_some_and(|o| o.wanted());
            let pause = if wanted || lost.elapsed() < self.offline_cancel {
                wait
            } else {
                SLOW_RETRY
            };
            tokio::select! {
                () = sleep(pause) => {}
                () = self.shared.retry_now.notified() => {}
            }
            wait = (wait * 2).min(LONGEST_WAIT);
        }
    }

    /// Attaches to the same session again, waiting longer after each try.
    async fn reconnect(&mut self) -> Result<(Arc<Link>, Reader), End> {
        let shared = self.shared.clone();
        let events = self.events.clone();
        // Listening before the user can know of it, so no wish is missed.
        let mut given_up = pin!(shared.give_up.notified());
        given_up.as_mut().enable();
        self.tell(Event::Lost).await;
        let (link, reader, gap) = tokio::select! {
            opened = self.reopen() => opened.map_err(End::Lost)?,
            () = given_up => return Err(End::Lost(
                "gave up reconnecting; the remote session ends on its own after \
                 the server's idle timeout".into(),
            )),
            () = shared.closing.cancelled() => return Err(End::Closed),
            () = events.closed() => return Err(End::Closed),
        };
        *lock(&shared.link) = Some(link.clone());
        shared.flush(&link).await;
        // Two sizes in a row make the agent redraw its screen.
        let size = *lock(&shared.size);
        if let Some((cols, rows)) = size
            && cols > 1
        {
            let _ = shared.send_size(cols - 1, rows).await;
            let _ = shared.send_size(cols, rows).await;
        }
        // Told once keys can go out again.
        self.tell(Event::Reconnected { gap }).await;
        Ok((link, reader))
    }

    async fn reopen(&self) -> Result<(Arc<Link>, Reader, bool), String> {
        let deadline = Instant::now() + RECONNECT_WINDOW;
        let mut wait = (self.dialer.every / 4).min(Duration::from_millis(500));
        loop {
            let (cols, rows) = lock(&self.shared.size).unwrap_or_default();
            let mut hello = HelloPayload {
                session_id: self.shared.id.clone(),
                last_server_seq: self.last_seq,
                // The server may not have noticed that the old one is dead.
                steal: true,
                cols,
                rows,
                resume_id: String::new(),
                ..self.dialer.hello.clone()
            };
            if let Some(transcripts) = &mut hello.transcripts {
                transcripts.files.clear(); // in place since the start
            }
            let why = match self.dialer.open(&hello).await {
                Ok((link, reader, welcome)) if welcome.session_id == self.shared.id => {
                    return Ok((link, reader, welcome.gap));
                }
                Ok(_) => return Err("the server answered with another session".into()),
                Err(Error::Rejected { code, message }) if code != "busy" => {
                    return Err(format!(
                        "session ended while disconnected ({code}): {message}"
                    ));
                }
                Err(e) => e,
            };
            if Instant::now() > deadline {
                return Err(format!("could not reconnect within 10m0s: {why}"));
            }
            sleep(wait).await;
            wait = (wait * 2).min(LONGEST_WAIT);
        }
    }
}
