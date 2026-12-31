//! The Host’s local socket (spec §13.2) carries a hello line followed by ACP.

use std::fs::{File, OpenOptions};
use std::io::{self, BufReader, Read, Write};
use std::path::Path;
use std::process::{Command, Stdio};
use std::sync::Mutex;
use std::sync::atomic::{AtomicBool, Ordering};
use std::thread;
use std::time::{Duration, Instant};

use serde::{Deserialize, Serialize};
use socket2::{Domain, SockAddr, Socket, Type};

use crate::jsonrpc::read_line;
use crate::paths::{Paths, check_run_dir, is_socket, private_run_dir};

/// The hello's version; a peer of another is refused before any ACP.
pub const PROTOCOL_VERSION: i64 = 1;
/// The most a hello line may hold.
pub const MAX_HELLO: usize = 64 << 10;

/// The first line a client sends. `op` is `acp`, `ping` or `stop`.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct Hello {
    #[serde(rename = "sub2agentHost", default)]
    pub proto: i64,
    #[serde(default)]
    pub version: String,
    #[serde(default)]
    pub op: String,
    /// The default agent of this connection's new sessions.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub agent: String,
    /// A client using another endpoint or key must not inherit the Host
    /// process's environment overrides. Older clients see only local work.
    #[serde(
        rename = "cloudScope",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub cloud_scope: Option<String>,
    /// With `stop`: the version of the Host to replace. A Host of another
    /// version, or one that a client uses, stays. Hosts up to 0.2.2 ignore it.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub replace: String,
}

/// The Host's answer to a hello.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct HelloReply {
    #[serde(rename = "sub2agentHost", default)]
    pub proto: i64,
    #[serde(default)]
    pub version: String,
    #[serde(default)]
    pub ok: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub error: String,
    #[serde(default, skip_serializing_if = "is_zero")]
    pub live: usize,
}

fn is_zero(n: &usize) -> bool {
    *n == 0
}

#[derive(Debug, thiserror::Error)]
pub enum IpcError {
    #[error("a Local Host is already running for this config")]
    Running,
    #[error("no Local Host is running for this config")]
    NotRunning,
    #[error(
        "Local Host {running} is running for this config and does not work with this sub, {mine}: finish its work, run `sub host stop`, then retry"
    )]
    Version { running: String, mine: String },
    /// It went away, or is stopping.
    #[error("Local Host hello: {0}")]
    Hello(String),
    #[error("{0}")]
    Other(String),
    #[error(transparent)]
    Io(#[from] io::Error),
}

/// A Host's socket and the startup lock it holds for its life.
pub struct Listener {
    socket: Socket,
    paths: Paths,
    lock: Mutex<Option<File>>,
    /// Set by [`Listener::wake`]: a blocked accept returns `Interrupted`.
    woken: AtomicBool,
}

/// Claims the Host endpoint of `paths`. The startup lock serializes
/// concurrent starts: the loser gets [`IpcError::Running`]. A socket left by
/// a dead Host is removed only after it fails a liveness check under the
/// lock.
pub fn listen(paths: &Paths) -> Result<Listener, IpcError> {
    private_run_dir(&paths.run_dir)?;
    let mut options = OpenOptions::new();
    options.create(true).truncate(false).read(true).write(true);
    #[cfg(unix)]
    std::os::unix::fs::OpenOptionsExt::mode(&mut options, 0o600);
    let lock = options.open(&paths.lock)?;
    match lock.try_lock() {
        Ok(()) => {}
        Err(std::fs::TryLockError::WouldBlock) => return Err(IpcError::Running),
        Err(std::fs::TryLockError::Error(e)) => return Err(e.into()),
    }
    // From here on a failure drops `lock`, which releases it.
    if let Ok(meta) = std::fs::symlink_metadata(&paths.socket) {
        if meta.is_dir() || !is_socket(&meta) {
            let why = format!(
                "{} exists and is not a socket: remove it",
                paths.socket.display()
            );
            return Err(IpcError::Other(why));
        }
        if ping(paths, Duration::from_millis(500)).is_ok() {
            return Err(IpcError::Running);
        }
        std::fs::remove_file(&paths.socket)?;
    }
    let socket = Socket::new(Domain::UNIX, Type::STREAM, None)?;
    socket.bind(&SockAddr::unix(&paths.socket)?)?;
    let listener = Listener {
        socket,
        paths: paths.clone(),
        lock: Mutex::new(Some(lock)),
        woken: AtomicBool::new(false),
    };
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&paths.socket, std::fs::Permissions::from_mode(0o600))?;
    }
    listener.socket.listen(128)?;
    #[cfg(windows)]
    listener.socket.set_nonblocking(true)?;
    Ok(listener)
}

impl Listener {
    /// Waits for a client. Returns `Interrupted` once [`wake`](Self::wake)
    /// was called.
    pub fn accept(&self) -> io::Result<Socket> {
        #[cfg(unix)]
        loop {
            // The socket file may be gone (a cleared run folder), so a wake
            // cannot rely on connecting to it: look at the flag every so often.
            use rustix::event::{PollFd, PollFlags, Timespec, poll};
            if self.woken.load(Ordering::SeqCst) {
                return Err(io::ErrorKind::Interrupted.into());
            }
            let mut fds = [PollFd::new(&self.socket, PollFlags::IN)];
            let tick = Timespec {
                tv_sec: 0,
                tv_nsec: 200_000_000,
            };
            match poll(&mut fds, Some(&tick)) {
                Ok(0) => continue,
                Ok(_) => {}
                Err(rustix::io::Errno::INTR) => continue,
                Err(e) => return Err(e.into()),
            }
            match self.socket.accept() {
                Ok((socket, _)) => return Ok(socket),
                Err(e) if e.kind() == io::ErrorKind::WouldBlock => continue,
                Err(e) => return Err(e),
            }
        }
        #[cfg(windows)]
        loop {
            // A removed socket name also prevents the wake-up connection
            // on Windows. Keep shutdown independent of the directory entry.
            if self.woken.load(Ordering::SeqCst) {
                return Err(io::ErrorKind::Interrupted.into());
            }
            match self.socket.accept() {
                Ok((socket, _)) => {
                    socket.set_nonblocking(false)?;
                    return Ok(socket);
                }
                Err(e) if e.kind() == io::ErrorKind::WouldBlock => {
                    thread::sleep(Duration::from_millis(20));
                }
                Err(e) => return Err(e),
            }
        }
    }

    pub fn paths(&self) -> &Paths {
        &self.paths
    }

    /// Wakes a blocked [`accept`](Self::accept): at once by connecting to
    /// it, or on Unix within a moment when the socket file is gone.
    pub fn wake(&self) {
        self.woken.store(true, Ordering::SeqCst);
        if let Ok(addr) = SockAddr::unix(&self.paths.socket)
            && let Ok(s) = Socket::new(Domain::UNIX, Type::STREAM, None)
        {
            let _ = s.connect_timeout(&addr, Duration::from_millis(500));
        }
    }

    /// Removes the socket and releases the lock. Only the first call acts:
    /// a later one must not remove a socket a newer Host has since made.
    pub fn close(&self) {
        let Some(lock) = self.lock.lock().unwrap_or_else(|e| e.into_inner()).take() else {
            return;
        };
        let _ = self.socket.shutdown(std::net::Shutdown::Both);
        let _ = std::fs::remove_file(&self.paths.socket);
        let _ = lock.unlock();
    }
}

impl Drop for Listener {
    fn drop(&mut self) {
        self.close();
    }
}

/// A client's connection to a Host after the hello.
pub struct Connection {
    pub socket: Socket,
    /// Holds what the Host sent after its hello reply.
    pub reader: BufReader<Socket>,
    pub reply: HelloReply,
}

/// Writes one line as JSON.
pub fn write_json<T: Serialize>(socket: &Socket, value: &T) -> io::Result<()> {
    let mut line = serde_json::to_vec(value).map_err(io::Error::other)?;
    line.push(b'\n');
    (&*socket).write_all(&line)
}

/// Connects and exchanges the hello.
pub fn dial(paths: &Paths, mut hello: Hello, timeout: Duration) -> Result<Connection, IpcError> {
    check_run_dir(&paths.run_dir)?;
    let socket = Socket::new(Domain::UNIX, Type::STREAM, None)?;
    let addr = SockAddr::unix(&paths.socket)?;
    if socket.connect_timeout(&addr, timeout).is_err() {
        return Err(IpcError::NotRunning);
    }
    hello.proto = PROTOCOL_VERSION;
    socket.set_read_timeout(Some(timeout))?;
    socket.set_write_timeout(Some(timeout))?;
    write_json(&socket, &hello).map_err(|e| IpcError::Hello(e.to_string()))?;
    let mut reader = BufReader::with_capacity(MAX_HELLO, socket.try_clone()?);
    let line = match read_line(&mut reader, MAX_HELLO) {
        Ok(Some(line)) => line,
        Ok(None) => return Err(IpcError::Hello("EOF".into())),
        Err(e) => return Err(IpcError::Hello(e.to_string())),
    };
    let reply = serde_json::from_slice::<HelloReply>(&line)
        .ok()
        .filter(|r| r.proto != 0)
        .ok_or_else(|| IpcError::Other("Local Host sent a bad hello".into()))?;
    // Only an accepted ACP connection stays in use. After any other reply,
    // a refusal included, the Host closes at once, and macOS then fails
    // setsockopt with EINVAL, which would hide the reply.
    if hello.op == "acp" && reply.ok {
        socket.set_read_timeout(None)?;
        socket.set_write_timeout(None)?;
    }
    Ok(Connection {
        socket,
        reader,
        reply,
    })
}

fn simple(
    paths: &Paths,
    op: &str,
    replace: &str,
    timeout: Duration,
) -> Result<HelloReply, IpcError> {
    let hello = Hello {
        op: op.into(),
        replace: replace.into(),
        ..Hello::default()
    };
    let reply = dial(paths, hello, timeout)?.reply;
    if !reply.ok {
        return Err(IpcError::Other(reply.error));
    }
    Ok(reply)
}

/// Checks that a Host answers; the reply has its version.
pub fn ping(paths: &Paths, timeout: Duration) -> Result<HelloReply, IpcError> {
    simple(paths, "ping", "", timeout)
}

/// Asks the Host to exit. Busy sessions make it refuse. Allow for both
/// shutdown grace periods and reaping before the startup lock is released.
pub fn stop(paths: &Paths) -> Result<HelloReply, IpcError> {
    simple(paths, "stop", "", Duration::from_secs(10))
}

/// Asks the Host to exit for another version's, if it is still `version` and
/// nobody uses it.
pub fn replace(paths: &Paths, version: &str) -> Result<HelloReply, IpcError> {
    simple(paths, "stop", version, Duration::from_secs(10))
}

/// Whether `a` is a later release than `b`. A development build is neither
/// before nor after anything.
fn later(a: &str, b: &str) -> bool {
    match (crate::release(a), crate::release(b)) {
        (Some(a), Some(b)) => a > b,
        _ => false,
    }
}

/// Opens an ACP connection to the Host of `paths`, starting one with
/// `start` when none answers. Concurrent callers converge on one Host.
///
/// Versions that speak the same protocol work together, so clients and the
/// Host upgrade one at a time. With `start`, an idle Host of another version
/// is replaced unless it is a later release; one in use is shared.
pub fn connect(
    paths: &Paths,
    version: &str,
    agent: &str,
    start: Option<&dyn Fn() -> io::Result<()>>,
) -> Result<Connection, IpcError> {
    connect_scoped(paths, version, agent, start, None)
}

/// Includes the caller's effective sign-in, accounting for environment
/// overrides which may differ from those of a long-running Host.
pub fn connect_configured(
    paths: &Paths,
    version: &str,
    agent: &str,
    start: Option<&dyn Fn() -> io::Result<()>>,
    config: &Path,
) -> Result<Connection, IpcError> {
    let cfg = sub_wire::config::load_client(config).map_err(|e| IpcError::Other(e.to_string()))?;
    connect_scoped(paths, version, agent, start, crate::cloud::scope(&cfg))
}

fn connect_scoped(
    paths: &Paths,
    version: &str,
    agent: &str,
    start: Option<&dyn Fn() -> io::Result<()>>,
    cloud_scope: Option<String>,
) -> Result<Connection, IpcError> {
    let hello = |version: &str| {
        let hello = Hello {
            version: version.into(),
            op: "acp".into(),
            agent: agent.into(),
            cloud_scope: cloud_scope.clone(),
            ..Hello::default()
        };
        dial(paths, hello, Duration::from_secs(5))
    };
    let attempt = || {
        let mut conn = hello(version)?;
        let running = conn.reply.version.clone();
        let other = conn.reply.proto != PROTOCOL_VERSION || running != version;
        if !conn.reply.ok && other {
            // Hosts up to 0.2.2 take their own version only.
            if start.is_some() && conn.reply.proto == PROTOCOL_VERSION {
                conn = hello(&running)?;
            }
            if !conn.reply.ok {
                return Err(IpcError::Version {
                    running,
                    mine: version.into(),
                });
            }
        }
        if !conn.reply.ok {
            return Err(IpcError::Other(format!("Local Host: {}", conn.reply.error)));
        }
        Ok(conn)
    };
    let Some(start) = start else {
        return attempt();
    };
    if let Ok(host) = ping(paths, Duration::from_secs(5))
        && host.version != version
        && !later(&host.version, version)
    {
        // A refusal means that it is in use: then it is shared.
        let _ = replace(paths, &host.version);
    }
    let deadline = Instant::now() + Duration::from_secs(10);
    let mut started: Option<Instant> = None;
    loop {
        let next = attempt();
        let retry = matches!(next, Err(IpcError::NotRunning | IpcError::Hello(_)));
        if !retry || Instant::now() > deadline {
            return next;
        }
        // Again after a while: one started beside a stopping Host gives up.
        if matches!(next, Err(IpcError::NotRunning))
            && started.is_none_or(|at| at.elapsed() > Duration::from_secs(3))
        {
            start().map_err(|e| IpcError::Other(format!("start Local Host: {e}")))?;
            started = Some(Instant::now());
        }
        thread::sleep(Duration::from_millis(50));
    }
}

/// Runs `exe args...` as an auto-started Host that outlives this process,
/// logging to the Host's log. On Unix the Host makes itself a session
/// leader (see [`detach_self`]).
pub fn start_detached(paths: &Paths, exe: &Path, args: &[&str]) -> io::Result<()> {
    crate::private::create_dir(&paths.state)?;
    spawn_detached(exe, args, crate::private::append(&paths.log())?)
}

/// Runs `exe args...` in the background, printing to `log`.
pub fn spawn_detached(exe: &Path, args: &[&str], log: File) -> io::Result<()> {
    let mut cmd = Command::new(sub_wire::program::current(exe));
    cmd.args(args)
        .stdin(Stdio::null())
        .stdout(log.try_clone()?)
        .stderr(log);
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        const CREATE_NEW_PROCESS_GROUP: u32 = 0x200;
        const DETACHED_PROCESS: u32 = 0x8;
        cmd.creation_flags(CREATE_NEW_PROCESS_GROUP | DETACHED_PROCESS);
    }
    // The child is not waited for: it runs on alone.
    drop(cmd.spawn()?);
    Ok(())
}

/// Makes a process started by [`spawn_detached`] its own session leader, so
/// that it outlives the terminal that started it.
pub fn detach_self() {
    #[cfg(unix)]
    let _ = rustix::process::setsid();
}

/// Relays ACP between stdio and a Host connection until either side ends:
/// the end of stdin closes the connection's write side, and the Host's
/// close ends the relay.
pub fn pipe(
    conn: Connection,
    stdin: impl Read + Send + 'static,
    mut stdout: impl Write,
) -> io::Result<()> {
    let socket = conn.socket;
    let writer = socket.try_clone()?;
    thread::spawn(move || {
        let mut stdin = stdin;
        let _ = io::copy(&mut stdin, &mut &writer);
        let _ = writer.shutdown(std::net::Shutdown::Write);
    });
    let mut reader = conn.reader;
    let result = copy_flushing(&mut reader, &mut stdout);
    let _ = socket.shutdown(std::net::Shutdown::Both);
    result
}

/// Copies and flushes after every read, so that each message leaves at once.
fn copy_flushing(from: &mut impl Read, to: &mut impl Write) -> io::Result<()> {
    let mut buf = vec![0u8; 64 << 10];
    loop {
        match from.read(&mut buf) {
            Ok(0) => return to.flush(),
            Ok(n) => {
                to.write_all(&buf[..n])?;
                to.flush()?;
            }
            Err(e) if e.kind() == io::ErrorKind::Interrupted => {}
            Err(e) => return Err(e),
        }
    }
}
