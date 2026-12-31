//! Serves a [`Host`] on its local socket.

use std::io::{self, BufReader, Read, Write};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, PoisonError};
use std::thread;
use std::time::Duration;

use socket2::Socket;

use crate::host::Host;
use crate::ipc::{Hello, HelloReply, Listener, MAX_HELLO, PROTOCOL_VERSION, write_json};
use crate::jsonrpc::{MAX_MESSAGE_BYTES, read_line};

type Waker = Arc<dyn Fn() + Send + Sync>;

/// Ends a serving loop, from any thread.
#[derive(Clone, Default)]
pub struct Stop {
    flag: Arc<AtomicBool>,
    waker: Arc<Mutex<Option<Waker>>>,
}

impl Stop {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn stop(&self) {
        self.flag.store(true, Ordering::SeqCst);
        let waker = lock(&self.waker).clone();
        if let Some(wake) = waker {
            wake();
        }
    }

    pub fn stopped(&self) -> bool {
        self.flag.load(Ordering::SeqCst)
    }
}

/// Accepts clients until `stop` is called, a client asks the Host to stop,
/// or the Host stays idle for `idle_exit`. Ends every session before it
/// returns.
pub fn serve(
    host: &Arc<Host>,
    listener: &Arc<Listener>,
    stop: &Stop,
    idle_exit: Option<Duration>,
) -> io::Result<()> {
    {
        let listener = listener.clone();
        *lock(&stop.waker) = Some(Arc::new(move || listener.wake()));
    }
    let end = {
        let stop = stop.clone();
        Arc::new(move || stop.stop())
    };
    if let Some(limit) = idle_exit {
        let (host, stop, end) = (host.clone(), stop.clone(), end.clone());
        thread::spawn(move || {
            if host.wait_idle(limit, || stop.stopped()) {
                host.log(&format!("idle for {}s: exiting", limit.as_secs()));
                end();
            }
        });
    }
    let (defer_stop_reply, pending_stops) = std::sync::mpsc::channel();
    let mut workers = Vec::new();
    let mut result = Ok(());
    while !stop.stopped() {
        let accepted = listener.accept();
        if stop.stopped() {
            break;
        }
        let socket = match accepted {
            Ok(socket) => socket,
            Err(e) if e.kind() == io::ErrorKind::Interrupted => continue,
            Err(e) => {
                result = Err(e);
                break;
            }
        };
        // Shutdown must wake blocked readers, but keeping a socket clone
        // alive here would leak a descriptor for every finished connection.
        let socket = Arc::new(Peer {
            socket,
            closed: AtomicBool::new(false),
        });
        let peer = Arc::downgrade(&socket);
        let (host, end) = (host.clone(), end.clone());
        let defer_stop_reply = defer_stop_reply.clone();
        let worker = thread::spawn(move || {
            handle(&host, &socket, &|| {
                let _ = defer_stop_reply.send(socket.clone());
                end();
            });
        });
        workers.push((peer, worker));
        workers.retain(|(_, w)| !w.is_finished());
    }
    *lock(&stop.waker) = None;
    // Keep the startup lock until the old generation has stopped.
    let cleanup = host.shutdown_and_wait();
    listener.close();
    // A successful stop means the endpoint is available for an immediate
    // restart. Retain the requesting sockets through process cleanup only.
    for peer in pending_stops.try_iter() {
        let reply = HelloReply {
            proto: PROTOCOL_VERSION,
            version: host.version(),
            ok: cleanup.is_ok(),
            error: cleanup.err().unwrap_or_default().into(),
            ..HelloReply::default()
        };
        let _ = peer.socket.set_write_timeout(Some(Duration::from_secs(5)));
        let _ = write_json(&peer.socket, &reply);
    }
    for (peer, _) in &workers {
        if let Some(peer) = peer.upgrade() {
            peer.close();
        }
    }
    for (_, worker) in workers {
        let _ = worker.join();
    }
    result
}

fn lock<T>(m: &Mutex<T>) -> std::sync::MutexGuard<'_, T> {
    m.lock().unwrap_or_else(PoisonError::into_inner)
}

// A duplicated Windows AF_UNIX handle can keep a pending read or write
// alive even after shutdown. Share one socket and make both directions
// interruptible. Unix uses blocking I/O and shutdown wakes it directly.
struct Peer {
    socket: Socket,
    closed: AtomicBool,
}

impl Peer {
    fn close(&self) {
        if !self.closed.swap(true, Ordering::AcqRel) {
            let _ = self.socket.shutdown(std::net::Shutdown::Both);
        }
    }

    fn transfer(&self, mut op: impl FnMut(&Socket) -> io::Result<usize>) -> io::Result<usize> {
        while !self.closed.load(Ordering::Acquire) {
            match op(&self.socket) {
                Err(e) if cfg!(windows) && e.kind() == io::ErrorKind::WouldBlock => {
                    thread::sleep(Duration::from_millis(5));
                }
                result => return result,
            }
        }
        Ok(0)
    }
}

impl Read for &Peer {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        self.transfer(|mut s| s.read(buf))
    }
}

impl Write for &Peer {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        self.transfer(|mut s| s.write(buf))
    }

    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

/// Runs one client connection: the hello, then ACP lines.
fn handle(host: &Arc<Host>, peer: &Arc<Peer>, stop_host: &dyn Fn()) {
    let socket = &peer.socket;
    let mut reader = BufReader::with_capacity(64 << 10, peer.as_ref());
    let _ = socket.set_read_timeout(Some(Duration::from_secs(10)));
    let Ok(Some(line)) = read_line(&mut reader, MAX_HELLO) else {
        return;
    };
    let _ = socket.set_read_timeout(None);
    let version = host.version();
    let reply = |mut r: HelloReply| {
        r.proto = PROTOCOL_VERSION;
        r.version.clone_from(&version);
        let _ = socket.set_write_timeout(Some(Duration::from_secs(5)));
        let _ = write_json(socket, &r);
        let _ = socket.set_write_timeout(None);
    };
    let refuse = |error: &str, live: usize| HelloReply {
        error: error.into(),
        live,
        ..HelloReply::default()
    };
    let Some(hello) = serde_json::from_slice::<Hello>(&line)
        .ok()
        .filter(|h| h.proto != 0)
    else {
        return reply(refuse("expected a sub2agent Host hello", 0));
    };
    match hello.op.as_str() {
        "ping" => {
            return reply(HelloReply {
                ok: true,
                live: host.live_count(),
                ..HelloReply::default()
            });
        }
        "stop" => {
            // Sessions only kept for a reconnect resume from the index.
            let live = host.busy_count();
            if live > 0 {
                return reply(refuse("sessions are live: close them first", live));
            }
            if !hello.replace.is_empty() {
                if hello.replace != version {
                    return reply(refuse("this Host has another version", 0));
                }
                if host.has_clients() {
                    return reply(refuse("a client is connected", 0));
                }
            }
            host.log("stop requested");
            return stop_host();
        }
        "acp" => {}
        op => return reply(refuse(&format!("unknown op {op}"), 0)),
    }
    // The protocol says what works together, not the release: the user may
    // upgrade while older terminals are open.
    if hello.proto != PROTOCOL_VERSION {
        return reply(refuse("version mismatch", 0));
    }
    reply(HelloReply {
        ok: true,
        ..HelloReply::default()
    });

    #[cfg(windows)]
    if let Err(e) = socket.set_nonblocking(true) {
        host.log(&format!("client socket: {e}"));
        return;
    }
    let conn = host.connect_scoped(&hello.agent, hello.cloud_scope);
    let cut = peer.clone();
    conn.out.on_cut(Box::new(move || cut.close()));
    let writer = {
        let (out, peer) = (conn.out.clone(), peer.clone());
        thread::spawn(move || {
            out.run(|line| {
                let mut framed = Vec::with_capacity(line.len() + 1);
                framed.extend_from_slice(line);
                framed.push(b'\n');
                peer.as_ref().write_all(&framed)
            });
            // A client cut off for falling behind loses its socket too.
            peer.close();
        })
    };
    loop {
        match read_line(&mut reader, MAX_MESSAGE_BYTES) {
            Ok(Some(line)) => {
                if !line.trim_ascii().is_empty() {
                    host.receive(conn.id, &line);
                }
            }
            Ok(None) => break,
            Err(e) => {
                host.log(&format!("client: {e}"));
                break;
            }
        }
    }
    // Flush what is queued (replies to the last requests), then close.
    host.release(conn.id);
    conn.out.wait_done(Duration::from_secs(5));
    peer.close();
    let _ = writer.join();
}
