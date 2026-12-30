//! One running agent process: the live generation of one session.

use std::collections::VecDeque;
use std::io::{BufRead, BufReader, Read, Write};
use std::process::{Child, ChildStdin, Command, Stdio};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Condvar, Mutex, MutexGuard, PoisonError, mpsc};
use std::thread;
use std::time::Duration;

use crate::agents::Agent;
use crate::bridge::{Bridge, Out};
use crate::codex::CodexBridge;
use crate::jsonrpc::{MAX_MESSAGE_BYTES, Msg, read_line};
use crate::opencode::{OpencodeBridge, Server};
use crate::outbox::Outbox;

/// What a runtime reports to the Host.
pub enum Event {
    Message(Msg),
    /// A line that is no ACP message; the Host logs why.
    Bad(String),
    /// The process is gone, with the reason if it failed.
    Exited(Option<String>),
}

pub type Sink = Arc<dyn Fn(Event) + Send + Sync>;
pub type Log = Arc<dyn Fn(&str) + Send + Sync>;

/// A running agent as the Host sees it. Crate `remote` adds one that runs
/// in the cloud; the Host treats both alike.
pub trait Link: Send + Sync {
    /// Queues one message for the agent.
    fn send(&self, msg: &Msg);
    /// Ends the agent: it gets `grace` to exit on its own. Does not wait.
    fn stop(&self, grace: Duration);
}

/// The process and whether it has been reaped: only an unreaped process's
/// group may be signalled, since a reaped id can belong to another one.
struct Proc {
    child: Child,
    reaped: bool,
}

pub struct Runtime {
    /// ACP for the agent; with a bridge, translated by its own thread.
    input: Arc<Outbox>,
    stdin: Arc<Outbox>,
    bridged: bool,
    proc: Arc<Mutex<Proc>>,
    exited: Arc<(Mutex<bool>, Condvar)>,
    stopping: AtomicBool,
}

fn lock<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    m.lock().unwrap_or_else(PoisonError::into_inner)
}

impl Runtime {
    /// Starts `agent` in `dir`. `sink` gets every message and, last, the exit.
    pub fn start(
        agent: &Agent,
        dir: &str,
        version: &str,
        log: Log,
        sink: Sink,
    ) -> Result<Self, String> {
        let mut server = None;
        let bridge = match agent.translate.as_str() {
            "" => None,
            "codex" => Some(Bridge::Codex(CodexBridge::new(version))),
            "opencode" => {
                server = Some(Server::new()?);
                Some(Bridge::Opencode(OpencodeBridge::default()))
            }
            other => return Err(format!("{}: unknown translation {other:?}", agent.id)),
        };
        let (program, args) = agent
            .command
            .split_first()
            .ok_or_else(|| format!("{} has no command", agent.id))?;
        let mut cmd = Command::new(sub_wire::program::current(program.as_ref()));
        if agent.source == crate::agents::SOURCE_LOCAL {
            // Local vendor agents use their own credentials. Apply the
            // user's explicit agent.env after removing inherited Host state.
            cmd.env_remove("SUB2AGENT_TOKEN")
                .env_remove("SUB2AGENT_HOST_CLOUD_SCOPE");
        }
        cmd.args(args);
        if server.is_some() {
            // Off for ACP clients, which seldom have a way to ask.
            cmd.env("OPENCODE_ENABLE_QUESTION_TOOL", "1");
        }
        cmd.current_dir(dir)
            .envs(agent.env.iter().map(|(k, v)| (k, v.expose())))
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped());
        if let Some(server) = &server {
            server.configure(&mut cmd);
        }
        own_group(&mut cmd);
        let mut child = cmd
            .spawn()
            .map_err(|e| format!("start {}: {e}", agent.id))?;
        let (Some(stdin), Some(stdout), Some(stderr)) =
            (child.stdin.take(), child.stdout.take(), child.stderr.take())
        else {
            return Err(format!("start {}: no pipes", agent.id));
        };
        let rt = Runtime {
            input: Arc::default(),
            stdin: Arc::default(),
            bridged: bridge.is_some(),
            proc: Arc::new(Mutex::new(Proc {
                child,
                reaped: false,
            })),
            exited: Arc::default(),
            stopping: AtomicBool::new(false),
        };
        let prefix = format!("{}: ", agent.id);
        let (said, last_words) = mpsc::channel();
        spawn(move || {
            let _ = said.send(log_lines(stderr, &prefix, &log));
        });
        let out = rt.stdin.clone();
        spawn(move || write_lines(&out, stdin));
        let bridge = bridge.map(|bridge| {
            Arc::new(Bridged {
                bridge: Mutex::new(bridge),
                stdin: rt.stdin.clone(),
                sink: sink.clone(),
                server,
                exited: rt.exited.clone(),
            })
        });
        if let Some(bridge) = &bridge {
            let (input, bridge) = (rt.input.clone(), bridge.clone());
            spawn(move || {
                input.run(|line| {
                    if let Ok(msg) = Msg::parse(line) {
                        bridge.drive(|b| b.from_client(msg));
                    }
                    Ok(())
                });
            });
        }
        let (proc, exited, input, stdin) = (
            rt.proc.clone(),
            rt.exited.clone(),
            rt.input.clone(),
            rt.stdin.clone(),
        );
        spawn(move || {
            let failed = read_agent(stdout, bridge.as_ref(), &sink);
            if failed.is_some() {
                kill(&proc);
            }
            let status = reap(&proc);
            input.close();
            stdin.close();
            *lock(&exited.0) = true;
            exited.1.notify_all();
            let mut why = failed.or(status);
            if let Some(why) = &mut why
                && !killed(why)
                // A program it left behind may keep stderr open.
                && let Ok(Some(said)) = last_words.recv_timeout(LAST_WORDS)
            {
                *why = format!("{why} (its log: {said})");
            }
            sink(Event::Exited(why));
        });
        Ok(rt)
    }
}

impl Link for Runtime {
    fn send(&self, msg: &Msg) {
        let target = if self.bridged {
            &self.input
        } else {
            &self.stdin
        };
        target.push(msg.encode());
    }

    fn stop(&self, grace: Duration) {
        if self.stopping.swap(true, Ordering::SeqCst) {
            return;
        }
        let (input, stdin, bridged) = (self.input.clone(), self.stdin.clone(), self.bridged);
        let (proc, exited) = (self.proc.clone(), self.exited.clone());
        spawn(move || {
            // What was queued still reaches the agent, then its stdin closes.
            input.close();
            if bridged {
                input.wait_done(grace);
            }
            stdin.close();
            let (done, changed) = &*exited;
            let waited = changed
                .wait_timeout_while(lock(done), grace, |done| !*done)
                .map(|(done, _)| *done)
                .unwrap_or(false);
            if !waited {
                kill(&proc);
            }
        });
    }
}

/// A bridge and all that its output goes to.
struct Bridged {
    bridge: Mutex<Bridge>,
    stdin: Arc<Outbox>,
    sink: Sink,
    /// The HTTP server of opencode.
    server: Option<Server>,
    exited: Arc<(Mutex<bool>, Condvar)>,
}

impl Bridged {
    /// Takes one step and delivers what it led to.
    fn drive(self: &Arc<Self>, step: impl FnOnce(&mut Bridge) -> Out) {
        let out = {
            let mut bridge = lock(&self.bridge);
            let out = step(&mut bridge);
            out.agent.iter().for_each(|m| self.stdin.push(m.encode()));
            out
        };
        self.deliver(out);
    }

    fn deliver(self: &Arc<Self>, out: Out) {
        out.client
            .into_iter()
            .for_each(|m| (self.sink)(Event::Message(m)));
        for request in out.http {
            let this = self.clone();
            spawn(move || {
                let outcome = match &this.server {
                    Some(server) => server.request(&request),
                    None => Err("it has no server".into()),
                };
                this.drive(|b| b.answered(request.token, outcome));
            });
        }
        if out.follow {
            let this = self.clone();
            spawn(move || this.follow());
        }
    }

    /// Follows the server's events for as long as the agent runs.
    fn follow(self: &Arc<Self>) {
        let Some(server) = &self.server else {
            return;
        };
        loop {
            // It ends with the process; anything else is worth a new try.
            let _ = server.follow(|event| self.drive(|b| b.event(&event)));
            let (done, changed) = &*self.exited;
            let ended = changed
                .wait_timeout_while(lock(done), Duration::from_secs(1), |done| !*done)
                .map_or(true, |(done, _)| *done);
            if ended {
                return;
            }
        }
    }
}

fn spawn(f: impl FnOnce() + Send + 'static) {
    // Without a thread the runtime cannot work; the spawn fails only when
    // the system is out of resources, and the Host then sees the agent exit.
    let _ = thread::Builder::new().spawn(f);
}

/// Reads the agent's messages until its stdout ends. Returns why reading
/// failed, if it did.
fn read_agent(stdout: impl Read, bridge: Option<&Arc<Bridged>>, sink: &Sink) -> Option<String> {
    let mut reader = BufReader::with_capacity(64 << 10, stdout);
    loop {
        let line = match read_line(&mut reader, MAX_MESSAGE_BYTES) {
            Ok(Some(line)) => line,
            Ok(None) => return None,
            Err(e) => return Some(e.to_string()),
        };
        if line.trim_ascii().is_empty() {
            continue;
        }
        let Some(bridge) = bridge else {
            sink(match Msg::parse(line.trim_ascii()) {
                Ok(msg) => Event::Message(msg),
                Err(why) => Event::Bad(why),
            });
            continue;
        };
        let mut bad = None;
        bridge.drive(|b| {
            b.from_agent(&line).unwrap_or_else(|why| {
                bad = Some(why);
                Out::default()
            })
        });
        if let Some(why) = bad {
            sink(Event::Bad(why));
        }
    }
}

fn write_lines(out: &Outbox, mut stdin: ChildStdin) {
    out.run(|line| {
        stdin.write_all(line)?;
        stdin.write_all(b"\n")?;
        stdin.flush()
    });
}

/// How long to wait for the rest of stderr once the agent is gone.
const LAST_WORDS: Duration = Duration::from_millis(500);
/// Of stderr this much is searched for the reason why the agent ended.
const KEPT_LINES: usize = 40;
const REASON_CHARS: usize = 300;

/// Labels each line an agent writes to stderr. Control characters go: the
/// log may be shown in a terminal. Returns the line that says best why the
/// agent ended.
fn log_lines(stderr: impl Read, prefix: &str, log: &Log) -> Option<String> {
    let mut kept = VecDeque::new();
    let reader = BufReader::with_capacity(64 << 10, stderr);
    for line in reader.split(b'\n') {
        let Ok(line) = line else {
            break;
        };
        let clean = printable(&String::from_utf8_lossy(&line));
        log(&format!("{prefix}{clean}"));
        if !clean.trim().is_empty() {
            if kept.len() == KEPT_LINES {
                kept.pop_front();
            }
            kept.push_back(clean.trim().chars().take(REASON_CHARS).collect());
        }
    }
    reason(&kept)
}

/// Whether someone else ended the agent: then its log does not say why.
fn killed(status: &str) -> bool {
    ["signal: 9 ", "signal: 15 "]
        .iter()
        .any(|signal| status.starts_with(signal))
}

/// The last line about an error, since a stack trace or a version may
/// follow it, or else the last line.
fn reason(lines: &VecDeque<String>) -> Option<String> {
    let mut last = lines.iter().rev();
    last.clone()
        .find(|line| line.to_lowercase().contains("error"))
        .or_else(|| last.next())
        .cloned()
}

/// `text` without colours and other control sequences.
fn printable(text: &str) -> String {
    let mut out = String::new();
    let mut chars = text.chars().peekable();
    while let Some(c) = chars.next() {
        if c == '\u{1b}' && chars.next_if_eq(&'[').is_some() {
            // Up to the letter that ends the sequence.
            let _ = chars.by_ref().find(|c| ('@'..='~').contains(c));
        } else if !c.is_control() {
            out.push(c);
        }
    }
    out
}

/// Waits for the process to end and reaps it, under the lock that `kill`
/// takes, so a kill never reaches a reused id.
fn reap(proc: &Mutex<Proc>) -> Option<String> {
    loop {
        {
            let mut p = lock(proc);
            match p.child.try_wait() {
                Ok(Some(status)) => {
                    p.reaped = true;
                    return (!status.success()).then(|| status.to_string());
                }
                Ok(None) => {}
                Err(e) => {
                    p.reaped = true;
                    return Some(e.to_string());
                }
            }
        }
        thread::sleep(Duration::from_millis(20));
    }
}

#[cfg(unix)]
fn own_group(cmd: &mut Command) {
    std::os::unix::process::CommandExt::process_group(cmd, 0);
}

#[cfg(windows)]
fn own_group(cmd: &mut Command) {
    const CREATE_NEW_PROCESS_GROUP: u32 = 0x200;
    const CREATE_NO_WINDOW: u32 = 0x0800_0000;
    std::os::windows::process::CommandExt::creation_flags(
        cmd,
        CREATE_NEW_PROCESS_GROUP | CREATE_NO_WINDOW,
    );
}

#[cfg(not(any(unix, windows)))]
fn own_group(_cmd: &mut Command) {}

/// Kills the process and everything it started.
fn kill(proc: &Mutex<Proc>) {
    let mut p = lock(proc);
    if p.reaped {
        return;
    }
    #[cfg(unix)]
    {
        use rustix::process::{Pid, Signal, kill_process_group};
        // Fails only when nothing is left to kill.
        let _ = kill_process_group(Pid::from_child(&p.child), Signal::KILL);
    }
    #[cfg(windows)]
    {
        let taskkill = std::env::var_os("SystemRoot")
            .map(|r| {
                std::path::PathBuf::from(r)
                    .join("System32")
                    .join("taskkill.exe")
            })
            .unwrap_or_else(|| "taskkill".into());
        let _ = Command::new(taskkill)
            .args(["/T", "/F", "/PID", &p.child.id().to_string()])
            .output();
    }
    let _ = p.child.kill();
}
