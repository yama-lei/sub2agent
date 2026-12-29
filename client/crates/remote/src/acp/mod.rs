//! `sub acp <agent>`: an editor speaks ACP on stdio and the agent runs on
//! the server, as Go's `internal/testsupport/peer/acp.go`.
//!
//! `initialize` and sub2agent's own sign-in are answered here, and the
//! server is dialled only once a key is configured, so a fresh machine can
//! find out how to sign in. Once connected, the editor's messages go to the
//! remote agent with its file system and terminal switched off, the agent's
//! messages pass the client's own allowlist, and the agent's tool calls run
//! here behind the gate. Approvals are the editor's: it asks the user.

mod auth;
mod filter;
mod rpc;

use std::collections::BTreeMap;
use std::path::PathBuf;
use std::sync::{Arc, Mutex};
use sub_wire::acp::{LOST_AGENT, LOST_CONNECTION, LOST_UNREACHABLE, LOST_UNSENT};

use sub_wire::config::ClientConfig;
use sub_wire::json::RawJson;
use sub_wire::proto;
use tokio::io::{AsyncBufRead, AsyncBufReadExt, AsyncRead, AsyncWrite, AsyncWriteExt, BufReader};
use tokio::sync::Mutex as AsyncMutex;

pub use auth::{LOGIN_FLAG, LOGIN_METHOD_ID, setup_hint};
pub use filter::{filter_agent, lock_initialize, locked_capabilities};

use crate::error::plain;
use crate::{Error, Event, Events, Network, Options, Session, connect};
use auth::{authenticate_reply, configured, local_initialize, method_id, with_login_method};
use filter::wants_terminal_auth;
use rpc::{AUTH_REQUIRED, INTERNAL, INVALID_REQUEST, MAX_MESSAGE_BYTES, Msg};

/// The id of the editor's `initialize`, sent again to the remote agent when
/// the connection opens after a local `initialize`.
const REPLAY_INIT_ID: &str = r#""sub2agent-init""#;

/// Reads the config again, after a sign-in in another process.
pub type Reload = Arc<dyn Fn() -> Result<ClientConfig, String> + Send + Sync>;
/// Takes one diagnostic line; stdout belongs to the protocol.
pub type Log = Arc<dyn Fn(&str) + Send + Sync>;

/// What `sub acp` serves.
#[derive(Clone)]
pub struct AcpOptions {
    /// Empty: the config's default agent, else claude.
    pub agent: String,
    pub model: String,
    /// The local workspace, absolute.
    pub cwd: PathBuf,
    pub home: Option<PathBuf>,
    /// The config file named in hints.
    pub config_path: Option<PathBuf>,
    pub network: Network,
    pub reload: Reload,
    pub log: Log,
    /// Reported as `agentInfo.version` before a cloud connection.
    pub version: String,
}

/// Serves one editor until it or the server ends the session. An error is
/// for the editor's log: the agent ended badly or the connection was lost.
pub async fn serve<R, W>(
    mut config: ClientConfig,
    mut options: AcpOptions,
    input: R,
    output: W,
) -> Result<(), String>
where
    R: AsyncRead + Unpin + Send + 'static,
    W: AsyncWrite + Unpin + Send + 'static,
{
    if options.agent.is_empty() {
        options.agent = config.default_agent.clone();
    }
    if options.agent.is_empty() {
        options.agent = "claude".into();
    }
    proto::valid_agent_name(&options.agent).map_err(|e| e.to_string())?;
    if !options.model.is_empty() {
        proto::valid_model(&options.model).map_err(|e| e.to_string())?;
    }
    let log = options.log.clone();
    let path = options.config_path.clone();

    let mut editor = Editor {
        out: Arc::new(AsyncMutex::new(Box::new(output))),
        terminal: false,
        merge_init: None,
        drop_id: None,
    };
    let mut reader = BufReader::with_capacity(64 << 10, input);
    let mut init_params: Option<RawJson> = None;
    loop {
        let (line, more) = read_line(&mut reader).await;
        if let Some(m) = request(&line) {
            // A sign-in may have changed while a client was looking at
            // its login options. Never fall back to previous credentials or
            // local policy after a failed reload.
            if init_params.is_some() || m.method == "authenticate" {
                match (options.reload)() {
                    Ok(fresh) => config = fresh,
                    Err(e) => {
                        log(&format!("sub2agent: reading config: {e}"));
                        let reply = rpc::error_response(
                            m.id.0.as_ref(),
                            INTERNAL,
                            "Could not reload the client config. Fix the config and retry.",
                        );
                        editor.write(&reply).await;
                        if more {
                            continue;
                        }
                        return Ok(());
                    }
                }
            }
            match m.method.as_str() {
                "initialize" => {
                    init_params = Some(m.params.0.clone().unwrap_or_default());
                    editor.terminal = wants_terminal_auth(&m.params);
                    if configured(&config) {
                        match open(&config, &options).await {
                            Ok((session, events)) => {
                                editor.merge_init = Some(m.id_key());
                                let pending = vec![lock_initialize(&line)];
                                return tunnel(
                                    session, events, reader, editor, pending, config, options,
                                )
                                .await;
                            }
                            Err(e) => log(&format!("sub2agent: {e}")),
                        }
                    }
                    let reply =
                        local_initialize(m.id.0.as_ref(), editor.terminal, &options.version);
                    editor.write(&reply).await;
                }
                "authenticate" => {
                    editor
                        .write(&authenticate_reply(&m, &config, path.as_deref()))
                        .await;
                }
                _ => {
                    let Some(params) = init_params.clone() else {
                        let reply = rpc::error_response(
                            m.id.0.as_ref(),
                            INVALID_REQUEST,
                            "initialize first",
                        );
                        editor.write(&reply).await;
                        if more {
                            continue;
                        }
                        return Ok(());
                    };
                    if !configured(&config) {
                        let reply = rpc::error_response(
                            m.id.0.as_ref(),
                            AUTH_REQUIRED,
                            &setup_hint(path.as_deref()),
                        );
                        editor.write(&reply).await;
                    } else {
                        match open(&config, &options).await {
                            Ok((session, events)) => {
                                editor.drop_id = Some(rpc::id_key(REPLAY_INIT_ID));
                                let id =
                                    RawJson::parse(REPLAY_INIT_ID).map_err(|e| e.to_string())?;
                                let replay =
                                    lock_initialize(&rpc::request(id, "initialize", Some(params)));
                                let pending = vec![replay, line];
                                return tunnel(
                                    session, events, reader, editor, pending, config, options,
                                )
                                .await;
                            }
                            Err(e) => {
                                let code = match &e {
                                    Error::Dial {
                                        status: Some(401), ..
                                    } => AUTH_REQUIRED,
                                    _ => INTERNAL,
                                };
                                let (id, text) = (m.id.0.as_ref(), e.to_string());
                                let reply = match &e {
                                    Error::Dial { down: true, .. } => {
                                        rpc::error_reason(id, code, &text, LOST_UNREACHABLE)
                                    }
                                    Error::Broken(_) => {
                                        rpc::error_reason(id, code, &text, LOST_CONNECTION)
                                    }
                                    _ => rpc::error_response(id, code, &text),
                                };
                                editor.write(&reply).await;
                            }
                        }
                    }
                }
            }
        }
        if !more {
            // The editor closed before any cloud work.
            return Ok(());
        }
    }
}

fn request(line: &[u8]) -> Option<Msg> {
    if line.trim_ascii().is_empty() {
        return None;
    }
    Msg::parse(line).ok().filter(Msg::is_request)
}

async fn open(config: &ClientConfig, options: &AcpOptions) -> Result<(Session, Events), Error> {
    let mut session = Options::new(options.agent.clone(), options.cwd.clone());
    session.home = options.home.clone();
    session.model = options.model.clone();
    session.size = None;
    session.config_path = options.config_path.clone();
    session.network = options.network.clone();
    connect(config, session).await
}

/// Requests of the editor the agent has not answered yet, by id.
type Waiting = Arc<Mutex<BTreeMap<String, RawJson>>>;

fn lock<T>(m: &Mutex<T>) -> std::sync::MutexGuard<'_, T> {
    m.lock().unwrap_or_else(std::sync::PoisonError::into_inner)
}

/// Relays both ways until the editor or the server ends the session.
async fn tunnel<R>(
    session: Session,
    mut events: Events,
    mut reader: BufReader<R>,
    editor: Editor,
    pending: Vec<Vec<u8>>,
    config: ClientConfig,
    options: AcpOptions,
) -> Result<(), String>
where
    R: AsyncRead + Unpin + Send + 'static,
{
    let waiting: Waiting = Arc::default();
    let editor = Arc::new(editor);
    for message in pending {
        forward(&session, &editor, &waiting, &message).await;
    }

    let closed = tokio_util::sync::CancellationToken::new();
    let from_editor = {
        let (session, editor, waiting, closed) = (
            session.clone(),
            editor.clone(),
            waiting.clone(),
            closed.clone(),
        );
        let path = options.config_path.clone();
        tokio::spawn(async move {
            loop {
                let (line, more) = read_line(&mut reader).await;
                if !line.trim_ascii().is_empty() {
                    if let Some(reply) = local_reply(&line, &config, path.as_deref()) {
                        editor.write(&reply).await;
                    } else {
                        forward(&session, &editor, &waiting, &lock_initialize(&line)).await;
                    }
                }
                if !more {
                    closed.cancel();
                    session.close("editor closed").await;
                    return;
                }
            }
        })
    };

    let log = options.log.clone();
    let mut reason = LOST_CONNECTION;
    let end = loop {
        let Some(event) = events.next().await else {
            break Ok(());
        };
        match event {
            Event::Acp(raw) => {
                let raw = raw.as_str().as_bytes();
                let (fwd, reply) = editor.check_agent(raw);
                if let Some(reply) = reply {
                    let _ = session.send_acp(to_raw(&reply)).await;
                }
                if let Some(fwd) = fwd {
                    if let Ok(m) = Msg::parse(&fwd)
                        && m.is_response()
                    {
                        lock(&waiting).remove(&m.id_key());
                    }
                    editor.write(&fwd).await;
                }
            }
            Event::Notice(text) => log(&format!("sub2agent: {}", plain(&text))),
            Event::ServerError { code, message } => log(&format!(
                "sub2agent: server error ({}): {}",
                plain(&code),
                plain(&message)
            )),
            Event::Ended(crate::End::Exited { code, reason: why }) => {
                reason = LOST_AGENT;
                break if code != 0 {
                    Err(format!(
                        "remote agent exited ({}, code {code})",
                        plain(&why)
                    ))
                } else {
                    Ok(())
                };
            }
            Event::Ended(crate::End::Closed) => break Ok(()),
            Event::Ended(crate::End::Lost(why)) => {
                if closed.is_cancelled() {
                    break Ok(());
                }
                break Err(why);
            }
            Event::Output(_)
            | Event::Clipboard { .. }
            | Event::Lost
            | Event::Reconnected { .. } => {}
        }
    };
    from_editor.abort();
    // What the agent never answered is unknown; say so, and send nothing again.
    let unanswered: Vec<RawJson> = std::mem::take(&mut *lock(&waiting)).into_values().collect();
    for id in unanswered {
        let reply = rpc::error_reason(Some(&id), INTERNAL, LOST_REQUEST, reason);
        editor.write(&reply).await;
    }
    end
}

/// Told for each editor request the agent had not answered when the
/// session ended.
pub const LOST_REQUEST: &str = "sub2agent: the connection to the server ended before the agent answered; whether the request took effect is unknown, and it is not sent again";
/// Told for an editor request that could not be sent at all.
pub const NOT_SENT: &str = "sub2agent: not connected to the server; the request was not sent";

async fn forward(session: &Session, editor: &Editor, waiting: &Waiting, message: &[u8]) {
    let request = Msg::parse(message).ok().filter(Msg::is_request);
    let id = request.as_ref().map(Msg::id_key);
    if let (Some(m), Some(id)) = (&request, &id)
        && Some(id) != editor.drop_id.as_ref()
        && let Some(raw) = m.id.0.clone()
    {
        lock(waiting).insert(id.clone(), raw);
    }
    if session.send_acp(to_raw(message)).await.is_err()
        && let (Some(m), Some(id)) = (request, id)
        && lock(waiting).remove(&id).is_some()
    {
        editor
            .write(&rpc::error_reason(
                m.id.0.as_ref(),
                INTERNAL,
                NOT_SENT,
                LOST_UNSENT,
            ))
            .await;
    }
}

/// Text that is not JSON goes as `null`, which the server drops; Go fails
/// to send it at all.
fn to_raw(message: &[u8]) -> RawJson {
    RawJson::parse(String::from_utf8_lossy(message).into_owned()).unwrap_or_default()
}

/// Answers sub2agent's own sign-in inside a session; the vendor agent never
/// sees it. `None`: forward the message.
fn local_reply(
    raw: &[u8],
    config: &ClientConfig,
    path: Option<&std::path::Path>,
) -> Option<Vec<u8>> {
    let m = Msg::parse(raw).ok()?;
    if !m.is_request() || m.method != "authenticate" {
        return None;
    }
    if method_id(&m).as_deref() != Some(LOGIN_METHOD_ID) {
        return None;
    }
    Some(authenticate_reply(&m, config, path))
}

/// The client's side of the editor's connection.
struct Editor {
    out: Arc<AsyncMutex<Box<dyn AsyncWrite + Unpin + Send>>>,
    /// The editor can run a terminal sign-in.
    terminal: bool,
    /// The forwarded `initialize`, whose result gets sub2agent's sign-in.
    merge_init: Option<String>,
    /// A replayed `initialize`, whose result the editor already had.
    drop_id: Option<String>,
}

impl Editor {
    async fn write(&self, raw: &[u8]) {
        let mut out = self.out.lock().await;
        let mut line = raw.to_vec();
        line.push(b'\n');
        let _ = out.write_all(&line).await;
        let _ = out.flush().await;
    }

    fn check_agent(&self, raw: &[u8]) -> (Option<Vec<u8>>, Option<Vec<u8>>) {
        let Ok(m) = Msg::parse(raw) else {
            return (None, None);
        };
        if m.is_response() {
            let key = m.id_key();
            if Some(&key) == self.drop_id.as_ref() {
                return (None, None);
            }
            if Some(&key) == self.merge_init.as_ref() {
                let (fwd, reply) = filter_agent(raw);
                return (fwd.map(|f| with_login_method(f, self.terminal)), reply);
            }
        }
        filter_agent(raw)
    }
}

/// One newline-ended message of at most [`MAX_MESSAGE_BYTES`], without the
/// line ending. `false`: the input ended (or broke, or the line was too
/// long) after this line.
async fn read_line<R: AsyncBufRead + Unpin>(reader: &mut R) -> (Vec<u8>, bool) {
    let mut line = Vec::new();
    loop {
        let buf = match reader.fill_buf().await {
            Ok(buf) if !buf.is_empty() => buf,
            _ => return (trim_end(line), false),
        };
        let (take, done) = match buf.iter().position(|b| *b == b'\n') {
            Some(at) => (at + 1, true),
            None => (buf.len(), false),
        };
        line.extend_from_slice(&buf[..take]);
        reader.consume(take);
        if line.len() > MAX_MESSAGE_BYTES {
            return (Vec::new(), false);
        }
        if done {
            return (trim_end(line), true);
        }
    }
}

fn trim_end(mut line: Vec<u8>) -> Vec<u8> {
    while matches!(line.last(), Some(b'\r' | b'\n')) {
        line.pop();
    }
    line
}
