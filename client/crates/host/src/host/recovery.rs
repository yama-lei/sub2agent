//! Losing an agent ends neither its session nor the conversation (spec
//! §13.16, layer 2). The session stays open as "interrupted"; the next
//! message starts the agent again with its own history and is then sent.
//! The turn that was running is never run again.

use std::collections::{BTreeMap, VecDeque};
use std::sync::Arc;
use std::time::{Duration, Instant};

use serde_json::{Value, json};
use sub_wire::acp::{
    INTERRUPTED_INTRO, LOST_CONNECTION, LOST_UNREACHABLE, LOST_UNSENT, META_CONNECTION,
    META_REPLACES, META_RESUME, OFFLINE, ONLINE, QUEUED, STOPPED,
};

use super::{Call, Due, Prompt, RpcError, Session, Start, State, Task, ext_error, random_id};
use crate::agents::Agent;
use crate::cloud;
use crate::display::Update;
use crate::index::SessionRecord;
use crate::jsonrpc::{AUTH_REQUIRED, INTERNAL, Msg, Object, Raw, decode, raw};
use crate::runtime::Link;
use crate::source::Source;

/// Retries slow down to this many times the first wait.
const SLOWEST: u32 = 30;
/// How often the connection may break while the conversation is reopened.
/// The server was reached, so more of the same will not help.
const MAX_BROKEN: u32 = 5;
/// Setting one option may reset another, so each may be set again.
const RESTORE_TRIES: u8 = 2;
/// Tool calls named to the user and the agent.
const NAMED: usize = 5;

/// A session whose agent is gone.
pub(super) struct Down {
    /// What happened, for the status.
    why: String,
    /// An agent was started and has yet to open the conversation.
    starting: bool,
    tries: u32,
    broken: u32,
    pub(super) retry: Option<Instant>,
    /// Why the message still waits.
    waiting: Option<String>,
    /// The setup the user had, to be restored.
    wanted: Object,
    restored: BTreeMap<String, u8>,
}

pub(super) enum Loss {
    Connection,
    /// With how it ended and what it said last, if that is known.
    Exited(Option<String>),
    /// It ignored a cancel.
    Stuck,
    /// The conversation opened instead needed its account.
    Yielded,
}

impl Loss {
    /// `text` and, if the agent said why it ended, that as well.
    fn explain(&self, text: &str) -> String {
        match self {
            Loss::Exited(Some(why)) => format!("{text}: {why}"),
            _ => text.into(),
        }
    }
}

/// The tool calls of one turn, in the order they appeared.
#[derive(Default)]
pub(super) struct Tools(Vec<Tool>);

struct Tool {
    id: String,
    title: String,
    status: String,
}

impl Tools {
    pub(super) fn track(&mut self, update: &Value) {
        let kind = update["sessionUpdate"].as_str().unwrap_or_default();
        let (true, Some(id)) = (
            matches!(kind, "tool_call" | "tool_call_update"),
            update["toolCallId"].as_str(),
        ) else {
            return;
        };
        let at = self.0.iter().position(|t| t.id == id);
        let at = at.unwrap_or_else(|| {
            self.0.push(Tool {
                id: id.into(),
                title: String::new(),
                status: String::new(),
            });
            self.0.len() - 1
        });
        let tool = &mut self.0[at];
        if let Some(title) = update["title"].as_str() {
            tool.title = title.chars().filter(|c| !c.is_control()).take(80).collect();
        }
        if let Some(status) = update["status"].as_str() {
            tool.status = status.into();
        }
    }

    /// How many finished, and which others may have run in part.
    fn summary(&self) -> (usize, Option<String>) {
        let done = |t: &&Tool| matches!(t.status.as_str(), "completed" | "failed");
        let finished = self.0.iter().filter(done).count();
        let open: Vec<_> = self.0.iter().filter(|t| !done(t)).collect();
        if open.is_empty() {
            return (finished, None);
        }
        let mut names: Vec<_> = open
            .iter()
            .take(NAMED)
            .map(|t| {
                if t.title.is_empty() {
                    "a tool"
                } else {
                    &t.title
                }
            })
            .map(String::from)
            .collect();
        if open.len() > NAMED {
            names.push(format!("{} more", open.len() - NAMED));
        }
        (finished, Some(names.join("; ")))
    }
}

impl Session {
    /// Whether a lost agent can be brought back: the conversation was open
    /// and someone who can go on with it is there.
    fn recoverable(&self, state: &State) -> bool {
        self.ready && self.clients.iter().any(|c| !state.opted(*c).print)
    }

    pub(super) fn same_agent(&self, source: &str, agent: &str) -> bool {
        self.rec.source == source && self.agent.id == agent
    }

    fn cloud(&self) -> bool {
        self.agent.id.starts_with(cloud::PREFIX)
    }

    /// Adds what the Host knows about a lost agent to a status.
    pub(super) fn runtime(&self, status: &mut Value) {
        let Some(down) = &self.down else {
            status["runtime"] = if self.ready { "live" } else { "starting" }.into();
            return;
        };
        let trying = down.starting || !self.queue.is_empty();
        status["runtime"] = if trying { "recovering" } else { "interrupted" }.into();
        status["interruption"] = down.why.clone().into();
        if let Some(why) = &down.waiting {
            status["waiting"] = why.clone().into();
        }
    }

    /// Stops the current process; what it still says is ignored.
    fn drop_process(&mut self, grace: Duration) {
        self.process.clear();
        self.offline = false;
        self.queued = false;
        self.calls.clear();
        self.link.stop(grace);
    }

    /// The next setting to put back, as a name and a request.
    fn next_setting(&mut self) -> Option<(&'static str, Raw)> {
        let down = self.down.as_mut()?;
        let session = &self.rec.native_id;
        for (name, request) in differences(&down.wanted, &self.setup, session) {
            let tries = down.restored.entry(name).or_default();
            if let Some(request) = request
                && *tries < RESTORE_TRIES
            {
                *tries += 1;
                return Some(request);
            }
        }
        None
    }
}

fn list(setup: &Object, key: &str) -> Vec<Value> {
    decode(setup.get(key).map(|v| &**v)).unwrap_or_default()
}

fn offers(option: &Value, value: &Value) -> bool {
    if option["type"] == "boolean" {
        return value.is_boolean();
    }
    let all = option["options"].as_array().into_iter().flatten();
    all.flat_map(|o| match o["options"].as_array() {
        Some(group) => group.iter().collect(),
        None => vec![o],
    })
    .any(|o| o["value"] == *value)
}

/// The settings in which `now` differs from `wanted`, each with the request
/// that restores it unless the agent no longer offers the value.
fn differences(
    wanted: &Object,
    now: &Object,
    session: &str,
) -> Vec<(String, Option<(&'static str, Raw)>)> {
    let mut out = Vec::new();
    let (old, new) = (list(wanted, "configOptions"), list(now, "configOptions"));
    for option in &old {
        let current = new.iter().find(|o| o["id"] == option["id"]);
        let value = &option["currentValue"];
        if current.is_some_and(|o| o["currentValue"] == *value) {
            continue;
        }
        let name = option["name"].as_str().or(option["id"].as_str());
        let request = current.filter(|o| offers(o, value)).map(|o| {
            let mut params =
                json!({ "sessionId": session, "configId": option["id"], "value": value });
            if o["type"] == "boolean" {
                params["type"] = "boolean".into();
            }
            ("session/set_config_option", raw(&params))
        });
        out.push((name.unwrap_or("an option").to_string(), request));
    }
    // Older agents have modes and models of their own; newer ones repeat
    // them there.
    for (key, current, all, id, param, category, method) in [
        (
            "modes",
            "currentModeId",
            "availableModes",
            "id",
            "modeId",
            "mode",
            "session/set_mode",
        ),
        (
            "models",
            "currentModelId",
            "availableModels",
            "modelId",
            "modelId",
            "model",
            "session/set_model",
        ),
    ] {
        if old
            .iter()
            .any(|o| o["category"] == category || o["id"] == category)
        {
            continue;
        }
        let read =
            |setup: &Object| -> Value { decode(setup.get(key).map(|v| &**v)).unwrap_or_default() };
        let (old, new) = (read(wanted), read(now));
        let value = &old[current];
        if value.is_null() || new[current] == *value {
            continue;
        }
        let offered = new[all]
            .as_array()
            .is_some_and(|a| a.iter().any(|v| v[id] == *value));
        let request = offered.then(|| {
            let mut params = json!({ "sessionId": session });
            params[param] = value.clone();
            (method, raw(&params))
        });
        out.push((category.into(), request));
    }
    out
}

/// Marks an error as the answer to a message that never left the Host.
fn unsent(mut error: RpcError) -> RpcError {
    let mut data: Object = decode(error.data.as_deref()).unwrap_or_default();
    data.insert("unsent".into(), raw(&true));
    error.data = Some(raw(&data));
    error.message = format!(
        "{}. Your message was not sent.",
        error.message.trim_end_matches(['.', ' '])
    );
    error
}

/// Whether a prompt may carry the note: a slash command must come first.
fn takes_note(prompt: &Object) -> bool {
    let blocks: Vec<Value> = decode(prompt.get("prompt").map(|v| &**v)).unwrap_or_default();
    !blocks
        .iter()
        .find_map(|b| b["text"].as_str())
        .is_some_and(|t| t.trim_start().starts_with('/'))
}

/// Puts the note before the user's own blocks.
pub(super) fn with_note(params: &Raw, note: &str) -> Option<Raw> {
    let mut object: Object = decode(Some(params))?;
    if !takes_note(&object) {
        return None;
    }
    let mut blocks: Vec<Raw> = decode(object.get("prompt").map(|v| &**v))?;
    blocks.insert(
        0,
        raw(&json!({ "type": "text", "text": note, "annotations": { "audience": ["assistant"] } })),
    );
    object.insert("prompt".into(), raw(&blocks));
    Some(raw(&object))
}

impl State {
    /// Starts a process for a session; returns its token and link.
    pub(super) fn launch(
        &mut self,
        rec: &SessionRecord,
        agent: &Agent,
        source: &Arc<dyn Source>,
    ) -> Result<(String, Box<dyn Link>), String> {
        let process = random_id("p_");
        let me = self.me.clone();
        let (sid, token) = (rec.id.clone(), process.clone());
        let sink = Arc::new(move |event| {
            if let Some(host) = me.upgrade() {
                host.agent_event(&sid, &token, event);
            }
        });
        let link = source.start(agent, &rec.workspace, &self.version, self.log.clone(), sink)?;
        self.processes.insert(process.clone());
        Ok((process, link))
    }

    /// Asks a new process to initialize for this session.
    pub(super) fn initialize_agent(&mut self, sid: &str, start: Start) {
        let version = self.version.clone();
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        let mut params = json!({
            "protocolVersion": 1,
            "clientCapabilities": s.display.locked(),
            "clientInfo": { "name": "sub2agent", "title": "sub2agent Local Host", "version": version },
        });
        if s.cloud() {
            params["_meta"] = json!({ META_CONNECTION: true });
            if !s.server_session.is_empty() {
                params["_meta"][META_REPLACES] = s.server_session.clone().into();
            }
            if start.load && !s.rec.outcome.is_empty() {
                params["_meta"][META_RESUME] = s.rec.native_id.clone().into();
            }
        }
        s.call("initialize", raw(&params), Call::Initialize(start));
    }

    /// What the cloud worker says about its connection. While it is gone the
    /// agent runs on, and the worker keeps what the Host sends.
    pub(super) fn connection(&mut self, sid: &str, msg: &Msg) {
        let v: Value = decode(msg.params.as_deref()).unwrap_or_default();
        let grace = self.timers.cancel_grace;
        let Some(s) = self.live.get_mut(sid).filter(|s| s.cloud()) else {
            return;
        };
        match v["state"].as_str() {
            Some(ONLINE) => {
                if let Some(session) = v["serverSession"].as_str() {
                    s.server_session = session.into();
                }
                s.offline = false;
                s.queued = false;
                if s.stopping() {
                    // Only now does the agent hear of it.
                    s.due = Some((Instant::now() + grace, Due::Cancelled));
                }
            }
            Some(QUEUED) => {
                s.queued = true;
                self.make_room();
            }
            Some(OFFLINE) => s.offline = true,
            Some(STOPPED) => self.offline_too_long(sid),
            _ => {}
        }
    }

    /// A conversation that waits for an account gets the one of an idle
    /// conversation here: one that nobody has open, or the one its client
    /// leaves for it. Otherwise the client would keep the old one until the
    /// new one is there, which waits for the old one's account. Asked again
    /// whenever a session settles, since the old one may still wind down.
    pub(super) fn make_room(&mut self) {
        let waiting: Vec<_> = self
            .live
            .iter()
            .filter(|(_, s)| s.queued)
            .map(|(sid, _)| sid.clone())
            .collect();
        for sid in waiting {
            let Some(s) = self.live.get(&sid) else {
                continue;
            };
            let idle = |(other, o): &(&String, &Session)| {
                **other != sid
                    && o.same_agent(&s.rec.source, &s.agent.id)
                    && o.accepts_print()
                    && o.background.is_none()
            };
            let left = |(other, o): &(&String, &Session)| {
                o.clients.is_empty() || (s.leaving.as_ref() == Some(*other) && o.clients.len() == 1)
            };
            // One that nobody has open goes first.
            let found = self
                .live
                .iter()
                .filter(idle)
                .filter(left)
                .min_by_key(|(_, o)| o.clients.len())
                .map(|(other, _)| other.clone());
            let Some(other) = found else {
                continue;
            };
            // One account is enough.
            if let Some(s) = self.live.get_mut(&sid) {
                s.queued = false;
            }
            self.lost(&other, &Loss::Yielded);
        }
    }

    /// The server cancels the turn, and the worker has stopped its tools.
    /// The worker stays, to fetch what the agent still wrote.
    fn offline_too_long(&mut self, sid: &str) {
        let why = "The connection to the server was lost for too long";
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        if s.opening() {
            return self.end(sid, "the connection to the server was lost");
        }
        if s.down.is_some() {
            return self.recovery_failed(sid, ext_error(LOST_CONNECTION, why));
        }
        let outcome = match &s.task {
            None => return,
            Some(_) if s.stopping() => Ok(raw(&json!({ "stopReason": "cancelled" }))),
            Some(task) => {
                let (user, agent) = notes(why, &task.tools, After::Kept);
                s.note = Some(agent);
                Err(ext_error("interrupted", user))
            }
        };
        self.logf(&format!("session {sid}: turn stopped: {why}"));
        self.finish_task(sid, outcome);
    }

    /// The agent is gone: the session waits for the next message, or ends
    /// when nobody can go on with it.
    pub(super) fn lost(&mut self, sid: &str, loss: &Loss) {
        let Some(s) = self.live.get(sid) else {
            return;
        };
        if s.down.is_some() {
            let why = format!("{} stopped while reopening this conversation", s.agent.id);
            let why = loss.explain(&why);
            return self.recovery_failed(sid, RpcError::new(INTERNAL, why));
        }
        if !s.recoverable(self) {
            let why = match loss {
                Loss::Connection => "the connection to the server was lost",
                Loss::Exited(_) => "agent exited",
                Loss::Stuck => "agent did not finish after cancellation",
                Loss::Yielded => "another conversation needed its account",
            };
            return self.end(sid, &loss.explain(why));
        }
        self.interrupt(sid, loss);
    }

    fn interrupt(&mut self, sid: &str, loss: &Loss) {
        let grace = self.timers.stop_grace;
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        let cloud = s.cloud();
        let why = match loss {
            Loss::Connection => "The connection to the server was lost",
            Loss::Exited(_) if cloud => "The cloud agent or the connection to it ended",
            Loss::Exited(_) => &loss.explain("The agent stopped unexpectedly"),
            Loss::Stuck => "The agent did not stop in time and was shut down",
            Loss::Yielded => "Another conversation took its account",
        };
        s.ready = false;
        s.offline = false;
        s.down = Some(Down {
            why: why.into(),
            starting: false,
            tries: 0,
            broken: 0,
            retry: None,
            waiting: None,
            wanted: s.setup.clone(),
            restored: BTreeMap::new(),
        });
        let mut error = None;
        if let Some(task) = &s.task {
            let (user, agent) = notes(
                why,
                &task.tools,
                After::Gone {
                    cloud,
                    loads: s.loads,
                },
            );
            s.note = Some(agent);
            error = Some(ext_error("interrupted", user));
        }
        let forwards: Vec<_> = std::mem::take(&mut s.calls)
            .into_values()
            .filter_map(|call| match call {
                Call::Forward { conn, id, .. } => Some((conn, id)),
                _ => None,
            })
            .collect();
        for (conn, id) in forwards {
            self.fail(conn, id, ext_error("interrupted", why));
        }
        self.logf(&format!("session {sid}: interrupted: {why}"));
        self.close_asks(sid, None);
        if let Some(error) = error {
            self.finish_task(sid, Err(error));
        }
        if let Some(s) = self.live.get_mut(sid) {
            s.drop_process(grace);
        }
        self.recover(sid);
        self.settle(sid);
    }

    /// The prompt certainly never left this machine: it goes back to the
    /// front of the queue and counts as waiting.
    pub(super) fn prompt_unsent(&mut self, sid: &str) {
        let Some(s) = self.live.get(sid) else {
            return;
        };
        if s.recoverable(self)
            && let Some(s) = self.live.get_mut(sid)
            && let Some(task) = s.task.take()
        {
            let Task {
                from,
                params,
                waiters,
                op,
                note,
                ..
            } = task;
            s.background = None;
            s.note = note.or(s.note.take());
            s.queue.push_front(Prompt {
                from,
                waiters,
                params,
                op,
                shown: true,
            });
            let rec = s.rec.clone();
            // Undoes the outcome written ahead.
            self.put(rec);
        }
        self.lost(sid, &Loss::Connection);
    }

    /// Brings a lost agent back if a message waits and a client is there.
    pub(super) fn recover(&mut self, sid: &str) {
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        let Some(down) = &mut s.down else {
            return;
        };
        if down.starting || s.queue.is_empty() || s.clients.is_empty() {
            return;
        }
        down.retry = None;
        let rec = s.rec.clone();
        let started = self.reopen(&rec);
        let (agent, process, link) = match started {
            Ok(started) => started,
            Err(why) => {
                return self.recovery_failed(sid, ext_error("providerUnavailable", why));
            }
        };
        self.logf(&format!("session {sid}: {} started again", agent.id));
        let Some(s) = self.live.get_mut(sid) else {
            return link.stop(self.timers.stop_grace);
        };
        s.agent = agent;
        s.process = process;
        s.link = link;
        if let Some(down) = &mut s.down {
            down.starting = true;
            down.restored.clear();
        }
        self.initialize_agent(
            sid,
            Start {
                client: None,
                load: true,
            },
        );
    }

    fn reopen(&mut self, rec: &SessionRecord) -> Result<(Agent, String, Box<dyn Link>), String> {
        let cfg = self.config().map_err(|e| format!("client config: {e}"))?;
        let (agent, source) = self
            .resolve(&cfg, &rec.agent)
            .filter(|(a, _)| a.source == rec.source)
            .ok_or_else(|| format!("{}: is no longer configured", rec.agent))?;
        if !agent.available {
            return Err(format!("{}: {}", rec.agent, agent.reason));
        }
        let (process, link) = self.launch(rec, &agent, &source)?;
        Ok((agent, process, link))
    }

    /// An unreachable server keeps the message waiting. Any other answer is
    /// a refusal: the message goes back to its sender with the reason.
    pub(super) fn recovery_failed(&mut self, sid: &str, error: RpcError) {
        let timers = self.timers;
        self.logf(&format!("session {sid}: not resumed: {}", error.message));
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        s.drop_process(timers.stop_grace);
        let Some(down) = &mut s.down else {
            return;
        };
        down.starting = false;
        let reason = error.reason();
        if reason.as_deref() == Some(LOST_CONNECTION) {
            down.broken += 1;
        }
        let transient = match reason.as_deref() {
            Some(LOST_UNREACHABLE | LOST_UNSENT) => true,
            Some(LOST_CONNECTION) => down.broken < MAX_BROKEN,
            _ => false,
        };
        if !transient {
            down.waiting = None;
            down.tries = 0;
            down.broken = 0;
            self.return_queue(sid, error);
        } else if s.queue.is_empty() {
            down.waiting = None;
            down.tries = 0;
            down.broken = 0;
        } else {
            let wait = timers.retry * 2u32.saturating_pow(down.tries).min(SLOWEST);
            down.tries += 1;
            down.retry = Some(Instant::now() + wait);
            down.waiting = Some(error.message);
        }
        self.settle(sid);
    }

    /// Nothing waits for the agent any more, so an unfinished start is
    /// abandoned: it may never answer. The next message starts another.
    pub(super) fn give_up(&mut self, sid: &str) {
        let grace = self.timers.stop_grace;
        if let Some(s) = self.live.get_mut(sid).filter(|s| s.queue.is_empty())
            && let Some(down) = &mut s.down
        {
            let starting = std::mem::take(&mut down.starting);
            down.retry = None;
            down.waiting = None;
            down.tries = 0;
            down.broken = 0;
            if starting {
                s.drop_process(grace);
            }
        }
    }

    /// Gives every waiting message back.
    fn return_queue(&mut self, sid: &str, error: RpcError) {
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        let outcome = Err(unsent(error));
        let queue: VecDeque<_> = std::mem::take(&mut s.queue);
        for q in &queue {
            s.complete(q.op.as_deref(), &outcome);
        }
        for (conn, id) in queue.into_iter().flat_map(|q| q.waiters) {
            self.send(conn, &Msg::answer(id, outcome.clone()));
        }
    }

    /// Puts the user's settings back one by one, then opens the session.
    pub(super) fn restore(&mut self, sid: &str) {
        let Some(s) = self.live.get_mut(sid) else {
            return;
        };
        if let Some((method, params)) = s.next_setting() {
            let call = Call::Restore {
                method: method.into(),
                params: params.clone(),
            };
            return s.call(method, params, call);
        }
        let Some(down) = s.down.take() else {
            return;
        };
        let lost: Vec<_> = differences(&down.wanted, &s.setup, "")
            .into_iter()
            .map(|(name, _)| name)
            .collect();
        s.ready = true;
        let updates: Vec<_> = settings(&s.setup).collect();
        self.logf(&format!("session {sid}: resumed"));
        for update in updates {
            let notice = Msg::notification(
                "session/update",
                raw(&json!({ "sessionId": sid, "update": update })),
            );
            self.broadcast(sid, Update::new(notice, &update), None);
        }
        if !lost.is_empty() {
            // Its mode may decide what the agent does unasked.
            let why = format!(
                "The agent is back, but these settings could not be restored: {}. Check them, then send again",
                lost.join(", ")
            );
            self.return_queue(sid, ext_error("settingsChanged", why));
        }
        self.next_task(sid);
    }

    /// A sign-in refusal keeps its code and gains a hint.
    pub(super) fn sign_in_hint(&self, sid: &str, mut error: RpcError) -> RpcError {
        if error.code == AUTH_REQUIRED {
            let agent = self.live.get(sid).map(|s| s.agent.id.as_str());
            let agent = agent.unwrap_or_default();
            let action = if agent.starts_with(cloud::PREFIX) {
                "run `sub login` and reconnect"
            } else {
                "sign in with the agent's own CLI, then retry"
            };
            error.message = format!("{agent}: {} ({action})", error.message);
        }
        error
    }
}

/// The current settings as updates for the clients.
fn settings(setup: &Object) -> impl Iterator<Item = Value> {
    let options = setup.get("configOptions").and_then(|v| decode(Some(v)));
    let options = options
        .map(|v: Value| json!({ "sessionUpdate": "config_option_update", "configOptions": v }));
    let mode = setup
        .get("modes")
        .and_then(|v| decode::<Value>(Some(v)))
        .and_then(|m| m.get("currentModeId").cloned())
        .map(|m| json!({ "sessionUpdate": "current_mode_update", "currentModeId": m }));
    options.into_iter().chain(mode)
}

/// What became of the agent whose turn was interrupted.
enum After {
    Gone { cloud: bool, loads: bool },
    Kept,
}

/// What the user and the agent are told about an interrupted turn.
fn notes(why: &str, tools: &Tools, after: After) -> (String, String) {
    let (finished, open) = tools.summary();
    let mut user = format!("{why}, so this turn was interrupted. It will not run again.");
    let mut agent =
        format!("{INTERRUPTED_INTRO}{why}. That turn did not finish and is not being run again.\n");
    if finished > 0 {
        let calls = if finished == 1 { "call" } else { "calls" };
        user += &format!(" {finished} tool {calls} finished.");
        agent +=
            &format!("{finished} tool {calls} finished; you may not have seen every result.\n");
    }
    if let Some(open) = open {
        user += &format!(" May have run in part: {open}.");
        agent += &format!("These may have run in part: {open}.\n");
    }
    user += match after {
        After::Gone { cloud: true, .. } => {
            " Anything the agent wrote after the connection broke is not shown here."
        }
        After::Gone { .. } => "",
        After::Kept => {
            " What the agent wrote after the connection broke is shown if it can be reached again."
        }
    };
    user += match after {
        After::Gone { loads: false, .. } => {
            " This agent cannot reopen a conversation. Start a new conversation to go on."
        }
        _ => " Send a message to continue.",
    };
    agent += "Check the current state before repeating anything. The user's new message follows.\n";
    (user, agent)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn object(value: &Value) -> Object {
        decode(Some(&raw(value))).unwrap()
    }

    #[test]
    fn settings_are_restored_only_to_what_the_agent_offers() {
        let wanted = object(&json!({
            "configOptions": [
                { "id": "fast", "name": "Fast", "type": "boolean", "currentValue": true },
                { "id": "model", "name": "Model", "type": "select", "currentValue": "b" },
                { "id": "gone", "name": "Gone", "type": "select", "currentValue": "x" },
            ],
            "modes": { "currentModeId": "plan" },
        }));
        let now = object(&json!({
            "configOptions": [
                { "id": "fast", "type": "boolean", "currentValue": false },
                { "id": "model", "type": "select", "currentValue": "a",
                  "options": [{ "group": "g", "options": [{ "value": "a" }, { "value": "b" }] }] },
            ],
            "modes": { "currentModeId": "auto", "availableModes": [{ "id": "auto" }, { "id": "plan" }] },
        }));
        let out: Vec<_> = differences(&wanted, &now, "n")
            .into_iter()
            .map(|(name, request)| {
                let request = request.map(|(m, p)| (m, decode::<Value>(Some(&p)).unwrap()));
                (name, request)
            })
            .collect();
        let set = "session/set_config_option";
        let expected = vec![
            (
                "Fast".to_string(),
                Some((
                    set,
                    json!({ "sessionId": "n", "configId": "fast", "type": "boolean", "value": true }),
                )),
            ),
            (
                "Model".to_string(),
                Some((
                    set,
                    json!({ "sessionId": "n", "configId": "model", "value": "b" }),
                )),
            ),
            ("Gone".to_string(), None),
            (
                "mode".to_string(),
                Some((
                    "session/set_mode",
                    json!({ "sessionId": "n", "modeId": "plan" }),
                )),
            ),
        ];
        assert_eq!(out, expected);
        assert!(differences(&wanted, &wanted, "n").is_empty());
    }

    #[test]
    fn a_slash_command_stays_first_and_leaves_the_note_for_later() {
        let prompt = |text: &str| raw(&json!({ "prompt": [{ "type": "text", "text": text }] }));
        assert!(with_note(&prompt("/compact"), "note").is_none());
        let out: Value = decode(with_note(&prompt("go on"), "note").as_deref()).unwrap();
        assert_eq!(out["prompt"][0]["text"], "note");
        assert_eq!(out["prompt"][1]["text"], "go on");
    }
}
