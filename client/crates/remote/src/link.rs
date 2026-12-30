//! One WebSocket: sending, keepalive and noticing that it is dead.

use std::sync::{Arc, Mutex, PoisonError};
use std::time::Duration;

use futures::stream::{SplitSink, SplitStream};
use futures::{SinkExt, StreamExt};
use serde::Serialize;
use sub_wire::proto::{Envelope, FrameType};
use tokio::sync::{Mutex as AsyncMutex, Notify};
use tokio::time::{MissedTickBehavior, interval_at, timeout};
use tokio_tungstenite::tungstenite::{Bytes, Message};
use tokio_util::sync::CancellationToken;

use crate::dial::Socket;
use crate::error::Error;

/// The frame as it goes out, without a `seq`: only the messages of an
/// [`Outbox`](crate::outbox::Outbox) are numbered.
pub(crate) fn frame<T: Serialize + ?Sized>(
    kind: FrameType,
    id: &str,
    payload: &T,
) -> Result<String, Error> {
    Envelope::new(kind, 0, 0, id, payload)
        .and_then(|e| e.to_json())
        .map_err(|e| Error::Broken(e.to_string()))
}

pub(crate) struct Link {
    sink: AsyncMutex<SplitSink<Socket, Message>>,
    dead: CancellationToken,
    arrived: Mutex<Arrived>,
}

/// Which replies the server has surely read. Frames are read in order, so
/// the answer to a ping proves everything sent before it.
#[derive(Default)]
struct Arrived {
    pings: u64,
    /// For each reply, the pings sent before it.
    unproven: Vec<u64>,
}

enum Outgoing {
    Frame(String),
    Reply(String),
    Ping,
}

/// The connection is gone; nothing says whether the frame arrived.
pub(crate) struct Dead;

impl Link {
    /// Starts the keepalive: a ping `every` so often. The reader gives up
    /// after three intervals without any sign of life, so a tunnel that stays
    /// open but passes nothing is noticed.
    pub fn new(socket: Socket, every: Duration) -> (Arc<Link>, Reader) {
        let (sink, stream) = socket.split();
        let link = Arc::new(Link {
            sink: AsyncMutex::new(sink),
            dead: CancellationToken::new(),
            arrived: Mutex::default(),
        });
        let pinging = link.clone();
        tokio::spawn(async move {
            let mut tick = interval_at(tokio::time::Instant::now() + every, every);
            tick.set_missed_tick_behavior(MissedTickBehavior::Delay);
            loop {
                tokio::select! {
                    () = pinging.dead.cancelled() => return,
                    _ = tick.tick() => {}
                }
                if pinging.write(Outgoing::Ping).await.is_err() {
                    return;
                }
            }
        });
        let reader = Reader {
            stream,
            link: link.clone(),
            silence: every * 3,
            pinged: None,
        };
        (link, reader)
    }

    pub async fn send(&self, text: String) -> Result<(), Dead> {
        self.write(Outgoing::Frame(text)).await
    }

    /// Like `send`, for a reply whose loss the user must hear about.
    pub async fn send_reply(&self, text: String) -> Result<(), Dead> {
        self.write(Outgoing::Reply(text)).await
    }

    async fn write(&self, what: Outgoing) -> Result<(), Dead> {
        let sending = async {
            // Held to the end, so the counts follow the order on the wire.
            let mut sink = self.sink.lock().await;
            if self.dead.is_cancelled() {
                return Err(Dead);
            }
            let is_reply = matches!(what, Outgoing::Reply(_));
            let message = match what {
                Outgoing::Frame(text) | Outgoing::Reply(text) => Message::text(text),
                Outgoing::Ping => {
                    let mut arrived = self.arrived();
                    arrived.pings += 1;
                    Message::Ping(Bytes::from(arrived.pings.to_string()))
                }
            };
            sink.send(message).await.map_err(|_| Dead)?;
            if is_reply {
                let mut arrived = self.arrived();
                let pings = arrived.pings;
                arrived.unproven.push(pings);
            }
            Ok(())
        };
        let sent = tokio::select! {
            biased;
            sent = sending => sent,
            () = self.dead.cancelled() => Err(Dead),
        };
        if sent.is_err() {
            self.kill();
        }
        sent
    }

    fn arrived(&self) -> std::sync::MutexGuard<'_, Arrived> {
        self.arrived.lock().unwrap_or_else(PoisonError::into_inner)
    }

    fn proven(&self, pong: &[u8]) {
        let answered = std::str::from_utf8(pong).ok().and_then(|s| s.parse().ok());
        if let Some(answered) = answered {
            self.arrived().unproven.retain(|pings| *pings >= answered);
        }
    }

    /// How many replies may or may not have arrived.
    pub fn unproven(&self) -> usize {
        self.arrived().unproven.len()
    }

    pub fn is_dead(&self) -> bool {
        self.dead.is_cancelled()
    }

    /// Ends all sending and reading at once.
    pub fn kill(&self) {
        self.dead.cancel();
    }
}

pub(crate) struct Reader {
    stream: SplitStream<Socket>,
    link: Arc<Link>,
    silence: Duration,
    /// Told of every ping from the server.
    pub pinged: Option<Arc<Notify>>,
}

impl Drop for Reader {
    fn drop(&mut self) {
        self.link.kill();
    }
}

impl Reader {
    /// The next frame's bytes; `Err` is why there will be none.
    pub async fn next(&mut self) -> Result<Bytes, String> {
        self.next_within(self.silence).await
    }

    /// The same with another limit on the silence before it.
    pub async fn next_within(&mut self, silence: Duration) -> Result<Bytes, String> {
        loop {
            let message = tokio::select! {
                () = self.link.dead.cancelled() => return Err("the connection broke".into()),
                message = timeout(silence, self.stream.next()) => message,
            };
            match message {
                Err(_) => return Err("the server went silent".into()),
                Ok(None) => return Err("the server closed the connection".into()),
                Ok(Some(Err(e))) => return Err(e.to_string()),
                Ok(Some(Ok(message))) => match message {
                    Message::Text(_) | Message::Binary(_) => return Ok(message.into_data()),
                    Message::Pong(data) => self.link.proven(&data),
                    Message::Ping(_) => {
                        if let Some(pinged) = &self.pinged {
                            pinged.notify_one();
                        }
                    }
                    Message::Close(_) | Message::Frame(_) => {}
                },
            }
        }
    }
}
