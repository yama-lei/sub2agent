//! What goes to an agent whose worker may lose its connection and come back
//! (spec §13.16). Messages are numbered and kept until the server confirms
//! them; over the next connection the unconfirmed ones go out again, and the
//! server drops those it had.

use std::collections::{BTreeMap, VecDeque};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};

use serde_json::json;
use sub_wire::json::RawJson;
use sub_wire::proto::{AcpMsgPayload, Envelope, FrameType};
use tokio::sync::Notify;
use tokio_util::sync::CancellationToken;

use crate::link::Link;
use crate::mcp;

/// What an editor may have waiting; an agent's tool results always fit.
const MAX_WAITING: usize = 96 << 20;

#[derive(Default)]
pub(crate) struct Outbox {
    state: Mutex<State>,
    changed: Notify,
}

#[derive(Default)]
struct State {
    link: Option<Arc<Link>>,
    items: VecDeque<Item>,
    /// The number last given out.
    last: u64,
    bytes: usize,
    /// The agent is gone: nothing more is sent.
    ended: bool,
    /// Prompts without an answer, by request: their session.
    prompts: BTreeMap<String, String>,
}

struct Item {
    /// 0: it never left this machine.
    seq: u64,
    /// Written to the current connection.
    written: bool,
    lane: &'static str,
    raw: RawJson,
    /// Of an editor's request.
    key: Option<String>,
}

impl Item {
    fn message(raw: RawJson, key: Option<String>) -> Self {
        Item {
            seq: 0,
            written: false,
            lane: "",
            raw,
            key,
        }
    }
}

/// What to do about a cancel.
pub(crate) enum Cancelled {
    /// Nothing special: there is a connection.
    Send,
    /// The prompt never left, and never will.
    Unsent(String),
    /// It goes out first once there is a connection. `alone`: no other
    /// session has a turn, so all running tools belong to this one.
    Waits { alone: bool },
}

impl State {
    fn push(&mut self, item: Item) {
        self.bytes += item.raw.as_str().len();
        self.items.push_back(item);
    }

    fn cancel_first(&mut self, session: &str) {
        let raw = json!({"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":session}});
        let Ok(raw) = RawJson::parse(raw.to_string()) else {
            return;
        };
        self.bytes += raw.as_str().len();
        let at = self.items.iter().position(|i| i.seq == 0);
        let at = at.unwrap_or(self.items.len());
        self.items.insert(at, Item::message(raw, None));
    }

    /// Takes out the matching items that never left; returns their requests.
    fn remove(&mut self, matches: impl Fn(&str) -> bool) -> Vec<String> {
        let mut keys = Vec::new();
        self.items.retain(|item| match &item.key {
            Some(key) if item.seq == 0 && matches(key) => {
                keys.push(key.clone());
                false
            }
            _ => true,
        });
        self.bytes = self.items.iter().map(|i| i.raw.as_str().len()).sum();
        for key in &keys {
            self.prompts.remove(key);
        }
        keys
    }
}

impl Outbox {
    fn state(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// Writes what is posted, in order, until `stop`.
    pub async fn pump(self: Arc<Self>, stop: CancellationToken) {
        loop {
            while let Some((link, text)) = self.next() {
                if link.send(text).await.is_err() {
                    break;
                }
            }
            tokio::select! {
                () = stop.cancelled() => return,
                () = self.changed.notified() => {}
            }
        }
    }

    fn next(&self) -> Option<(Arc<Link>, String)> {
        let mut s = self.state();
        let link = s.link.clone().filter(|l| !l.is_dead() && !s.ended)?;
        let at = s.items.iter().position(|i| !i.written)?;
        let mut seq = s.items[at].seq;
        if seq == 0 {
            s.last += 1;
            seq = s.last;
        }
        let item = &mut s.items[at];
        (item.seq, item.written) = (seq, true);
        let payload = AcpMsgPayload {
            jsonrpc_raw: item.raw.clone(),
        };
        // Both are JSON already, so this cannot fail.
        let text = Envelope::new(FrameType::AcpMsg, seq, 0, item.lane, &payload)
            .and_then(|e| e.to_json())
            .ok()?;
        Some((link, text))
    }

    /// A message of the editor. `key` and `prompt`, the session, are those of
    /// a request. Refused when far too much waits.
    pub fn post(&self, raw: RawJson, key: Option<String>, prompt: Option<String>) -> bool {
        let mut s = self.state();
        if s.bytes + raw.as_str().len() > MAX_WAITING {
            return false;
        }
        if let (Some(key), Some(session)) = (&key, prompt) {
            s.prompts.insert(key.clone(), session);
        }
        s.push(Item::message(raw, key));
        drop(s);
        self.changed.notify_one();
        true
    }

    /// An answer of the tool provider.
    pub fn post_result(&self, raw: RawJson) {
        let mut item = Item::message(raw, None);
        item.lane = mcp::LANE;
        self.state().push(item);
        self.changed.notify_one();
    }

    /// The agent answered a request.
    pub fn answered(&self, key: &str) {
        self.state().prompts.remove(key);
    }

    /// The server has everything up to `seq`.
    pub fn confirm(&self, seq: u64) {
        let mut s = self.state();
        while let Some(item) = s.items.front()
            && item.seq != 0
            && item.seq <= seq
        {
            s.bytes -= item.raw.as_str().len();
            s.items.pop_front();
        }
    }

    pub fn detach(&self) {
        self.state().link = None;
    }

    /// Goes on over a new connection to a server that has everything up to
    /// `seq`. Refuses a number that was never given out.
    pub fn attach(&self, link: &Arc<Link>, seq: u64, ended: bool) -> bool {
        self.confirm(seq);
        let mut s = self.state();
        if seq > s.last {
            return false;
        }
        for item in &mut s.items {
            item.written = false;
        }
        s.link = Some(link.clone());
        s.ended = ended;
        drop(s);
        self.changed.notify_one();
        true
    }

    /// The agent is gone, and what it had not confirmed never reached it.
    pub fn ended(&self) -> bool {
        self.state().ended
    }

    /// The user wants a turn to stop.
    pub fn cancel(&self, session: &str) -> Cancelled {
        let mut s = self.state();
        if s.link.as_ref().is_some_and(|l| !l.is_dead()) {
            return Cancelled::Send;
        }
        let prompts = s.prompts.clone();
        let mine = |key: &str| prompts.get(key).is_some_and(|x| x == session);
        if let Some(key) = s.remove(mine).pop() {
            return Cancelled::Unsent(key);
        }
        s.cancel_first(session);
        Cancelled::Waits {
            alone: s.prompts.values().all(|x| x == session),
        }
    }

    /// The connection is gone for too long. Cancels every turn, and takes
    /// back the requests that never left. Returns those and the open prompts.
    pub fn stop(&self) -> (Vec<String>, Vec<String>) {
        let mut s = self.state();
        let unsent = s.remove(|_| true);
        let sessions: std::collections::BTreeSet<_> = s.prompts.values().cloned().collect();
        for session in sessions {
            s.cancel_first(&session);
        }
        let open = s.prompts.keys().cloned().collect();
        (unsent, open)
    }

    /// A request waits for a connection.
    pub fn wanted(&self) -> bool {
        let s = self.state();
        s.items.iter().any(|i| i.seq == 0 && i.key.is_some())
    }

    /// The requests that surely never reached the agent.
    pub fn unsent(&self) -> Vec<String> {
        let s = self.state();
        let unsent = s.items.iter().filter(|i| i.seq == 0 || s.ended);
        unsent.filter_map(|i| i.key.clone()).collect()
    }

    /// Tool results the server did not confirm.
    pub fn unproven(&self) -> usize {
        let s = self.state();
        s.items.iter().filter(|i| i.lane == mcp::LANE).count()
    }

    /// Everything posted was written, or there is nothing to write it to.
    pub fn idle(&self) -> bool {
        let s = self.state();
        s.link.is_none() || s.ended || s.items.iter().all(|i| i.written)
    }
}
