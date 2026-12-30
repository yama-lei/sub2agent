//! `sub mcp serve`: one folder of this machine for the external agents the
//! user connected to the server over MCP (spec §13.20).
//!
//! The server says which agent may do what. This side decides last: it knows
//! which level each tool needs and runs nothing above the user's own flag.

use std::collections::HashMap;
use std::future::Future;
use std::path::PathBuf;
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::time::Duration;

use serde_json::{Value, json};
use sub_gate::{Cancel, ToolCall, ToolResult};
use sub_wire::config::{ClientConfig, ShellPolicy};
use sub_wire::proto::{Envelope, FrameType, MachineHelloPayload, McpCallPayload, Payload};
use tokio::sync::Semaphore;
use tokio::time::{Instant, sleep, timeout};
use url::Url;

use crate::address::machine_url;
use crate::dial::{Network, dial};
use crate::error::{Error, plain};
use crate::hints::check_configured;
use crate::link::{Link, Reader, frame};
use crate::tools::Tools;

const READY_WAIT: Duration = Duration::from_secs(15);
const FIRST_RETRY: Duration = Duration::from_secs(1);
const LAST_RETRY: Duration = Duration::from_secs(60);
const MAX_CALLS: usize = 16;
/// How long stopped commands may take to end.
const STOP_WAIT: Duration = Duration::from_secs(5);
/// What a line in the terminal shows of a command.
const MAX_DETAIL: usize = 500;

/// What the user lets the agents do. Each level includes the lower ones.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub enum Level {
    Read,
    Write,
    Shell,
}

impl Level {
    pub fn as_str(self) -> &'static str {
        match self {
            Level::Read => "read",
            Level::Write => "write",
            Level::Shell => "shell",
        }
    }

    /// What a tool needs; `None` for one that is not served.
    fn of(tool: &str) -> Option<Level> {
        match tool {
            "Read" | "Glob" | "Grep" => Some(Level::Read),
            "Write" | "Edit" => Some(Level::Write),
            "Bash" | "BashOutput" => Some(Level::Shell),
            _ => None,
        }
    }
}

pub struct Options {
    /// The folder to share, an absolute path.
    pub folder: PathBuf,
    pub level: Level,
    /// How the user knows this machine.
    pub name: String,
    /// From [`sub_wire::config::machine_id`].
    pub machine_id: String,
    pub version: String,
    pub home: Option<PathBuf>,
    pub config_path: Option<PathBuf>,
    pub network: Network,
}

/// What the user should see, one line each. All text is safe to print.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Said {
    Online {
        folder: String,
        level: Level,
    },
    /// The connection is gone; it is tried again.
    Lost(String),
    Call {
        from: String,
        tool: String,
        /// The command, file or pattern.
        detail: String,
        /// Why it was not run.
        refused: Option<String>,
    },
}

type Say = Arc<dyn Fn(Said) + Send + Sync>;

/// Serves the folder until `stop` ends, or until coming back is pointless.
/// Commands that still run are stopped before this returns.
pub async fn serve(
    config: &ClientConfig,
    options: Options,
    say: impl Fn(Said) + Send + Sync + 'static,
    stop: impl Future<Output = ()>,
) -> Result<(), Error> {
    check_configured(config, options.config_path.as_deref())?;
    let url = machine_url(&config.server)?;
    let level = match config.policy.shell {
        ShellPolicy::Deny => options.level.min(Level::Write),
        ShellPolicy::Allow => options.level,
    };
    let tools = Tools::shared(
        config,
        &options.folder,
        options.home.as_deref(),
        options.config_path.as_deref(),
        level == Level::Shell,
    )?;
    let folder = tools.root().to_str().map(str::to_owned);
    let folder = folder.ok_or_else(|| Error::Setup("the folder's path is not Unicode".into()))?;
    let machine = Machine {
        calls: Arc::new(Calls {
            tools,
            level,
            active: Mutex::default(),
            free: Arc::new(Semaphore::new(MAX_CALLS)),
        }),
        hello: MachineHelloPayload {
            machine_id: options.machine_id,
            name: options.name,
            os: std::env::consts::OS.into(),
            folder,
            level: level.as_str().into(),
            version: options.version,
        },
        config,
        config_path: options.config_path,
        network: options.network,
        url,
        say: Arc::new(say),
    };
    let served = tokio::select! {
        why = machine.run() => Err(why),
        () = stop => Ok(()),
    };
    // No new call can come: the reader is gone.
    let calls = &machine.calls;
    calls.cancel_all();
    let _ = timeout(STOP_WAIT, calls.free.acquire_many(MAX_CALLS as u32)).await;
    calls.tools.stop().await;
    served
}

struct Machine<'a> {
    calls: Arc<Calls>,
    hello: MachineHelloPayload,
    config: &'a ClientConfig,
    config_path: Option<PathBuf>,
    network: Network,
    url: Url,
    say: Say,
}

/// Why a connection ended.
enum End {
    /// The server does not want this one back.
    Final(Error),
    Broken(String),
}

impl Machine<'_> {
    /// Stays connected; returns only when that cannot work any more.
    async fn run(&self) -> Error {
        let (mut wait, mut was_online) = (FIRST_RETRY, false);
        loop {
            let why = match self.connect().await {
                Ok((link, mut reader)) => {
                    was_online = true;
                    (self.say)(Said::Online {
                        folder: plain_line(&self.hello.folder),
                        level: self.calls.level,
                    });
                    let since = Instant::now();
                    let end = self.answer(&link, &mut reader).await;
                    // Nobody waits for these answers any more, and the agent
                    // was told that they may or may not have happened.
                    self.calls.cancel_all();
                    if since.elapsed() > LAST_RETRY {
                        wait = FIRST_RETRY;
                    }
                    match end {
                        End::Final(e) => return e,
                        End::Broken(why) => why,
                    }
                }
                Err(e) if !was_online || is_final(&e) => return e,
                Err(e) => e.to_string(),
            };
            (self.say)(Said::Lost(plain(&why)));
            sleep(wait).await;
            wait = (wait * 2).min(LAST_RETRY);
        }
    }

    async fn connect(&self) -> Result<(Arc<Link>, Reader), Error> {
        let every = self.config.keepalive_interval();
        let config_path = self.config_path.as_deref();
        let token = &self.config.token;
        let socket = dial(&self.network, &self.url, token, every * 3, config_path)
            .await
            .map_err(|e| match e {
                Error::Dial {
                    status: Some(404), ..
                } => Error::Dial {
                    status: Some(404),
                    down: false,
                    message: "this server does not offer MCP. Whoever runs it can switch it on \
                              with [mcp] enabled = true."
                        .into(),
                },
                e => e,
            })?;
        let (link, mut reader) = Link::new(socket, every);
        let gone = || Error::Broken("the connection broke at once".into());
        link.send(frame(FrameType::MachineHello, "", &self.hello)?)
            .await
            .map_err(|_| gone())?;
        let bytes = reader
            .next_within(READY_WAIT)
            .await
            .map_err(Error::Broken)?;
        match Envelope::from_slice(&bytes).and_then(|e| e.open()) {
            Ok(Payload::MachineReady(_)) => Ok((link, reader)),
            Ok(Payload::Error(e)) => Err(Error::Rejected {
                code: plain(&e.code),
                message: plain(&e.message),
            }),
            _ => Err(Error::Broken("the server's answer makes no sense".into())),
        }
    }

    async fn answer(&self, link: &Arc<Link>, reader: &mut Reader) -> End {
        loop {
            let bytes = match reader.next().await {
                Ok(bytes) => bytes,
                Err(why) => return End::Broken(why),
            };
            // A frame of a newer server is skipped, as is a broken one.
            let Ok(payload) = Envelope::from_slice(&bytes).and_then(|e| e.open()) else {
                continue;
            };
            match payload {
                Payload::McpCall(call) => self.calls.start(call, link, &self.say),
                Payload::McpCancel(p) => {
                    if let Some(stop) = self.calls.active().get(&p.call_id) {
                        stop.cancel();
                    }
                }
                Payload::Error(e) => {
                    return End::Final(Error::Rejected {
                        code: plain(&e.code),
                        message: plain(&e.message),
                    });
                }
                _ => {}
            }
        }
    }
}

fn is_final(e: &Error) -> bool {
    match e {
        Error::Setup(_) | Error::Rejected { .. } => true,
        Error::Dial { status, .. } => matches!(status, Some(401 | 403 | 404)),
        Error::Broken(_) => false,
    }
}

struct Calls {
    tools: Tools,
    level: Level,
    active: Mutex<HashMap<String, Cancel>>,
    free: Arc<Semaphore>,
}

impl Calls {
    fn active(&self) -> MutexGuard<'_, HashMap<String, Cancel>> {
        self.active.lock().unwrap_or_else(PoisonError::into_inner)
    }

    fn cancel_all(&self) {
        for stop in self.active().values() {
            stop.cancel();
        }
    }

    /// Why this call is not run here, whatever the server allowed.
    fn refusal(&self, tool: &str) -> Option<String> {
        match Level::of(tool) {
            None => Some(format!("this machine has no tool {:?}", plain_line(tool))),
            Some(needed) if needed > self.level => Some(format!(
                "{tool} is not allowed on this machine: it was not started with --allow-{}",
                needed.as_str()
            )),
            Some(_) => None,
        }
    }

    fn start(self: &Arc<Self>, call: McpCallPayload, link: &Arc<Link>, say: &Say) {
        let mut refused = self.refusal(&call.name);
        let mut arguments = match call.arguments.as_str() {
            "" => json!({}),
            _ => call.arguments.decode::<Value>().unwrap_or_default(),
        };
        if refused.is_none() && !arguments.is_object() {
            refused = Some("the arguments must be an object".into());
        }
        // Several agents share the machine: a `cd` of one must not move the
        // commands of another.
        if call.name == "Bash"
            && let Some(arguments) = arguments.as_object_mut()
        {
            arguments.insert("workdir".into(), json!(self.tools.root()));
        }
        let free = self.free.clone().try_acquire_owned();
        if refused.is_none() && free.is_err() {
            refused = Some("too many calls run on this machine; try again later".into());
        }
        let stop = Cancel::default();
        if refused.is_none() {
            let mut active = self.active();
            if active.contains_key(&call.call_id) {
                return;
            }
            active.insert(call.call_id.clone(), stop.clone());
        }
        say(Said::Call {
            from: plain_line(&call.from),
            tool: plain_line(&call.name),
            detail: detail(&arguments),
            refused: refused.clone(),
        });
        let (calls, link) = (self.clone(), link.clone());
        tokio::spawn(async move {
            let id = call.call_id.clone();
            let failed = |why: String| ToolResult {
                call_id: id.clone(),
                content: json!([{"type": "text", "text": why}]),
                is_error: true,
            };
            let result = match refused {
                Some(why) => failed(why),
                None => {
                    let call = ToolCall {
                        call_id: call.call_id,
                        name: call.name,
                        arguments,
                    };
                    let running = calls.clone();
                    let done =
                        tokio::task::spawn_blocking(move || running.tools.execute(call, &stop));
                    let done = done.await;
                    calls.active().remove(&id);
                    match done {
                        Ok(Some(result)) => result,
                        Ok(None) => failed("cancelled".into()),
                        Err(_) => failed("the local tool crashed".into()),
                    }
                }
            };
            // Without a connection there is nobody to tell.
            if let Ok(text) = frame(FrameType::McpResult, &id, &result) {
                let _ = link.send(text).await;
            }
            drop(free);
        });
    }
}

/// The part of a call that says what it touches.
fn detail(arguments: &Value) -> String {
    let get = |key| arguments.get(key).and_then(Value::as_str);
    let keys = ["command", "file_path", "pattern", "job_id"];
    let main = keys.into_iter().find_map(get).unwrap_or_default();
    match (get("pattern"), get("path")) {
        (Some(_), Some(path)) => plain_line(&format!("{main} in {path}")),
        _ => plain_line(main),
    }
}

/// One line that shows what it holds: no control characters, and none that
/// reorder or hide text.
fn plain_line(text: &str) -> String {
    let hidden = |c: char| matches!(c, '\u{200b}'..='\u{200f}' | '\u{2028}'..='\u{202e}' | '\u{2060}'..='\u{206f}' | '\u{feff}');
    let mut line: String = text
        .chars()
        .filter(|c| !hidden(*c))
        .map(|c| if c.is_control() { ' ' } else { c })
        .take(MAX_DETAIL)
        .collect();
    if text.chars().nth(MAX_DETAIL).is_some() {
        line.push_str(" … (cut)");
    }
    line
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_command_cannot_hide_in_the_terminal_line() {
        let shown = detail(&json!({"command": "ls\r\u{1b}[2Krm -rf x\n\u{202e}y"}));
        assert_eq!(shown, "ls  [2Krm -rf x y");
        let long = "a".repeat(MAX_DETAIL + 1);
        assert!(detail(&json!({"command": long})).ends_with("(cut)"));
    }

    #[test]
    fn the_machine_endpoint_is_beside_the_session_endpoint() {
        for (server, want) in [
            ("https://host", "wss://host/v1/machine"),
            ("wss://host/v1/session", "wss://host/v1/machine"),
            ("ws://h:1/sub/v1/session?a=b", "ws://h:1/sub/v1/machine"),
        ] {
            assert_eq!(machine_url(server).unwrap().as_str(), want);
        }
    }
}
