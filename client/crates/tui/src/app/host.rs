//! Change the foreground without granting later prompts permission to run.
//! A switch reuses the same Host, but opens a separate attachment. The old
//! conversation stays intact until its replacement has successfully opened.

use std::collections::HashMap;
use std::sync::Arc;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use acp_client::{AcpError, AgentCommand, AgentConnection, AgentEvent, HostStatus, schema as acp};
use serde_json::{Value, json};
use sub_core::{Phase, Queued, Session};
use tokio::sync::mpsc::UnboundedReceiver;

use super::{App, HINT_TIME, Stage, Task};
use crate::choices::one_line;
use crate::composer::Draft;
use crate::page::{Action, Page, Reply};
use crate::picker::{Item, Picker};
use crate::sessions::{self, Start};
use crate::{theme, transcript::Transcript};

const BACKGROUND: &str = "_com.subagent/session/background";
const STOP: &str = "_com.subagent/session/stop";
const DETACH: &str = "_com.subagent/session/detach";

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Leave {
    Stop,
    Background,
    Detach,
    Stay,
}

/// The user's destination after making a decision about the current turn.
pub(super) enum Destination {
    Quit,
    Picker,
    Open(AgentCommand, Start),
}

pub(super) struct Decision {
    page: u64,
    next: Destination,
    /// Capture the turn displayed when asking. Never re-read a newer task
    /// ID when the user finally confirms the old one.
    status: Option<HostStatus>,
}

pub struct Prepared {
    connection: Arc<AgentConnection>,
    receiver: UnboundedReceiver<AgentEvent>,
    session: Session,
}

/// An ordinary ACP program can choose arbitrary session IDs. Do not let
/// one of them claim the draft of a managed Host session.
#[derive(Eq, Hash, PartialEq)]
struct DraftKey {
    managed: bool,
    id: String,
}

/// The command was refused, not put off: the user has to repeat it.
const UNCONFIRMED: &str = "The Host has not confirmed this turn yet. Try again";

#[derive(Default)]
pub(super) struct Drafts {
    saved: HashMap<DraftKey, Draft>,
    opening: Option<DraftKey>,
}

impl App {
    pub(crate) fn managed(&self) -> bool {
        self.agent_label().is_some() || self.agents.relay.as_ref() == Some(&self.command)
    }

    pub(super) fn snapshot(&self) -> Option<&HostStatus> {
        self.session.as_ref()?.host_status()
    }

    pub(super) fn transitioning(&self) -> bool {
        self.confirming || self.preparing.is_some()
    }

    pub fn leave(&mut self) {
        let now = Instant::now();
        self.cancel_switch(now);
        self.navigate(Destination::Quit, now);
    }

    pub(super) fn park_turn(&mut self, now: Instant) {
        if self.phase() != Phase::Running || self.agent_gone() {
            return self.warn("No running turn to put in the background", now);
        }
        if !self.queued().is_empty() {
            return self.warn(
                "Take back queued messages with ↑ or let them finish first",
                now,
            );
        }
        let Some(status) = self.snapshot().filter(|s| s.running()).cloned() else {
            return self.warn(UNCONFIRMED, now);
        };
        self.decide(Leave::Background, Destination::Picker, status, now);
    }

    pub(super) fn navigate(&mut self, next: Destination, now: Instant) {
        if self.transitioning() {
            return self.warn("A switch is already in progress", now);
        }
        if !matches!(next, Destination::Quit) && (self.shell.is_some() || !self.queued().is_empty())
        {
            self.handover = None;
            return self.warn(
                "Wait for local work or take back queued messages with ↑",
                now,
            );
        }
        let offered = self
            .connection
            .as_ref()
            .is_some_and(|c| c.caps().host_background());
        if !offered || self.phase() != Phase::Running || self.agent_gone() {
            return self.arrive(next, false, now);
        }
        let quitting = matches!(next, Destination::Quit);
        let status = self.snapshot().filter(|s| s.running()).cloned();
        let shared = status.as_ref().is_some_and(|s| s.attachments > 1);
        let stop = if quitting {
            "Stop and exit"
        } else {
            "Stop and switch"
        };
        let mut choices = vec![];
        if shared {
            choices.push(("Leave other terminals connected", Leave::Detach));
        }
        if self
            .connection
            .as_ref()
            .is_some_and(|c| c.caps().host_stop())
        {
            choices.push((stop, Leave::Stop));
        }
        choices.push(("Continue in background", Leave::Background));
        choices.push(("Cancel", Leave::Stay));
        let items = choices
            .into_iter()
            .enumerate()
            .map(|(at, (label, leave))| Item {
                label: label.into(),
                detail: match leave {
                    Leave::Stop if shared => "stop for everyone".into(),
                    Leave::Stop if !self.queued().is_empty() => "discard queued input".into(),
                    Leave::Background => "this turn only".into(),
                    _ => String::new(),
                },
                hidden: String::new(),
                current: at == 0,
                action: Action::Leave(leave),
            })
            .collect();
        let mut picker = Picker::new("A turn is still running", "choose", items);
        if !self.queued().is_empty() {
            picker = picker.note("Take back queued input before continuing in the background");
        }
        // Keep the interaction in Session. Returning to it creates a new
        // guard, so dismissing this picker cannot answer the question.
        self.dialog = None;
        let page = self.show_page(|id| Page::picker(id, picker));
        self.leaving = Some(Decision { page, next, status });
    }

    pub(super) fn leave_when_over(&mut self, now: Instant) {
        let Some(decision) = self.leaving.take() else {
            return;
        };
        if self.page.as_ref().map(|p| p.id) != Some(decision.page) {
            self.sync_dialog(now);
        } else if self.phase() != Phase::Running {
            self.page = None;
            self.arrive(decision.next, false, now);
        } else if decision.status.as_ref().is_some_and(|before| {
            self.snapshot()
                .is_some_and(|s| s.active_task_id != before.active_task_id)
        }) {
            self.page = None;
            self.warn("The active turn changed. Choose again", now);
            self.sync_dialog(now);
        } else {
            self.leaving = Some(decision);
        }
    }

    pub fn left(&mut self, leave: Leave, now: Instant) {
        let Some(decision) = self.leaving.take() else {
            return;
        };
        self.page = None;
        if leave == Leave::Stay {
            self.handover = None;
            self.sync_dialog(now);
            return;
        }
        if self.phase() != Phase::Running {
            return self.arrive(decision.next, false, now);
        }
        if leave != Leave::Stop && !self.queued().is_empty() {
            self.warn(
                "Take back queued messages with ↑ or let them finish first",
                now,
            );
            return self.sync_dialog(now);
        }
        let Some(status) = decision.status.or_else(|| self.snapshot().cloned()) else {
            self.warn(UNCONFIRMED, now);
            return self.sync_dialog(now);
        };
        self.decide(leave, decision.next, status, now);
    }

    fn decide(&mut self, leave: Leave, next: Destination, status: HostStatus, now: Instant) {
        let Some(connection) = self.connection.clone() else {
            return;
        };
        self.confirming = true;
        let message = match leave {
            Leave::Stop => "Stopping this turn",
            Leave::Background => "Handing the turn to the Host",
            _ => "Leaving this conversation",
        };
        self.say(message, theme::DIM, now, HINT_TIME);
        self.spawn(async move {
            let result = tokio::time::timeout(
                Duration::from_secs(10),
                request(&connection, leave, &status),
            )
            .await;
            Task::Then(Box::new(move |app, now| {
                app.confirming = false;
                match result {
                    Ok(Ok(())) => app.arrive(
                        next,
                        leave == Leave::Background || leave == Leave::Detach,
                        now,
                    ),
                    Ok(Err(error)) => {
                        app.handover = None;
                        app.warn(
                            format!("The Host could not confirm: {}", one_line(&error.message)),
                            now,
                        );
                    }
                    Err(_) => app.warn(
                        "No confirmation from the Host. Check /sessions before retrying",
                        now,
                    ),
                }
            }))
        });
    }

    /// From this point a detached session must never be cancelled, closed
    /// or used to send a draft. Joining it again requires a new attachment.
    fn arrive(&mut self, next: Destination, detached: bool, now: Instant) {
        if !matches!(next, Destination::Quit) {
            let target = match &next {
                Destination::Open(_, Start::Reopen(info)) => Some(DraftKey {
                    managed: self.connection.is_none() || self.managed(),
                    id: info.session_id.to_string(),
                }),
                _ => None,
            };
            self.change_draft(self.draft_key(), target.as_ref());
            self.drafts.opening = target;
        }
        match next {
            Destination::Quit => {
                self.background = detached && self.snapshot().is_some_and(|s| s.attachments <= 1);
                self.quit = true;
            }
            Destination::Picker => {
                self.hint = None;
                self.release_current();
                self.pick_first_agent(now);
            }
            Destination::Open(command, start) => {
                if detached {
                    self.release_current();
                }
                self.prepare(command, start, now);
            }
        }
    }

    fn draft_key(&self) -> Option<DraftKey> {
        Some(DraftKey {
            managed: self.managed(),
            id: self.session.as_ref()?.session_id().to_string(),
        })
    }

    fn change_draft(&mut self, from: Option<DraftKey>, to: Option<&DraftKey>) {
        let next = to
            .and_then(|key| self.drafts.saved.remove(key))
            .unwrap_or_default();
        if let Some(draft) = self.composer.replace_draft(next)
            && let Some(key) = from
        {
            self.drafts.saved.insert(key, draft);
        }
        self.composer_scroll = 0;
        if let Some(key) = to
            && let Some(images) = self.pending_images.remove(&key.id)
        {
            for image in images {
                self.composer.add_image(image);
            }
        }
    }

    fn release_current(&mut self) {
        if let Some(old) = self.connection.take() {
            tokio::spawn(async move {
                old.shutdown().await;
            });
        }
        self.command = AgentCommand::default();
        self.previous = None;
        self.session = None;
        self.lobby = Session::new(acp::SessionId::new(""));
        self.transcript = Transcript::default();
        self.early.clear();
        self.dialog = None;
        self.covered_auth = None;
        self.load = None;
        self.dirs.clear();
        self.handover = None;
        self.watched = (false, false);
    }

    /// A target session may fail during initialize or session/new. Never
    /// shut down the source connection before the replacement is usable.
    fn prepare(&mut self, command: AgentCommand, start: Start, now: Instant) {
        self.abort();
        self.stage = Stage::Connecting;
        self.since = now;
        self.page = None;
        let cwd = self.cwd.clone();
        let leaving = self.session.as_ref().map(|s| s.session_id().clone());
        let attempt = Arc::new(command);
        self.preparing = Some(attempt.clone());
        self.job = Some(self.spawn(async move {
            let result = prepare((*attempt).clone(), start, cwd, leaving).await;
            Task::Prepared(attempt, result.map(Box::new))
        }));
    }

    /// Aborting the task alone is insufficient if a successful response is
    /// already queued. Only the currently active attempt can replace the UI.
    pub(super) fn cancel_switch(&mut self, now: Instant) -> bool {
        if self.preparing.take().is_none() {
            return false;
        }
        self.abort();
        self.switch_failed("Switch cancelled".into(), now);
        true
    }

    pub(super) fn switch_failed(&mut self, why: String, now: Instant) {
        self.handover = None;
        let texts = std::mem::take(&mut self.waiting)
            .iter()
            .map(Queued::typed)
            .collect::<Vec<_>>();
        self.composer.take_back(&texts);
        let target = self.drafts.opening.take();
        let source = self.draft_key();
        // A failed load returns the target draft to its own conversation.
        // For a failed new session, keep newly typed text unsent and
        // editable. If the source had a draft, ↑ recalls that new input.
        if target.is_some()
            || source
                .as_ref()
                .is_some_and(|k| self.drafts.saved.contains_key(k))
        {
            if target.is_none() {
                self.composer.clear();
            }
            self.change_draft(target, source.as_ref());
        }
        if self.session.is_some() {
            self.stage = Stage::Open;
            self.warn(why, now);
        } else {
            self.stage = Stage::Picking;
            self.lobby.notice(
                sub_core::NoticeLevel::Error,
                format!("{why}. Use /agent or /resume to choose again."),
            );
        }
        self.sync_dialog(now);
    }

    pub(super) fn prepared(
        &mut self,
        prepared: Prepared,
        now: Instant,
    ) -> UnboundedReceiver<AgentEvent> {
        let handover = self.handover.take();
        self.release_current();
        self.handover = handover;

        self.command = prepared.connection.command().clone();
        self.connection = Some(prepared.connection);
        self.session = Some(prepared.session);
        self.drafts.opening = None;
        self.ready(now);
        prepared.receiver
    }

    pub(super) fn reopen_selected(&mut self, info: Box<acp::SessionInfo>, now: Instant) {
        self.page = None;
        if self
            .session
            .as_ref()
            .is_some_and(|s| *s.session_id() == info.session_id)
        {
            return self.say("This conversation is open", theme::DIM, now, HINT_TIME);
        }
        self.handover = None;
        if self.managed() || self.connection.is_none() {
            let Some(command) = sessions::agent_id(&info).and_then(|id| self.agents.resolve(id))
            else {
                return self.warn("This agent is unavailable. Check /agent", now);
            };
            self.navigate(Destination::Open(command, Start::Reopen(info)), now);
        } else if self
            .connection
            .as_ref()
            .is_some_and(|c| c.caps().host_session())
        {
            self.navigate(
                Destination::Open(self.command.clone(), Start::Reopen(info)),
                now,
            );
        } else {
            self.begin(Start::Reopen(info), now);
        }
    }

    /// Workspace-wide, with no agent-specific default. A generic ACP
    /// program's own session list never enters this trusted route.
    pub(super) fn workspace_sessions(&mut self, live: bool, filter: &str) {
        let relay = if self.managed() || self.connection.is_none() {
            self.agents.relay.clone()
        } else {
            None
        };
        let current = self.connection.clone();
        let heading = if live {
            "Live work"
        } else {
            "Resume a conversation"
        };
        let picker = Picker::new(heading, "open", Vec::new())
            .filtered(filter)
            .note("Loading…");
        let id = self.show_page(|id| Page::picker(id, picker));
        // The interaction remains in the owning Session, not in this picker.
        // On return sync_dialog creates a fresh guard against type-ahead.
        self.dialog = None;
        self.session_picker = Some(id);
        self.hint = None;
        let cwd = self.cwd.clone();
        let open = self.session.as_ref().map(|s| s.session_id().clone());
        self.spawn(async move {
            let result = async {
                let mut rows = if let Some(command) = relay {
                    workspace_list(command, cwd).await?
                } else if let Some(connection) = current {
                    sessions::list(&connection, cwd).await?
                } else {
                    Vec::new()
                };
                if live {
                    rows.retain(|s| {
                        sessions::generation(s).is_some() && Some(&s.session_id) != open.as_ref()
                    });
                }
                rows.sort_by_key(sessions::rank);
                Ok(rows)
            }
            .await;
            Task::Page(id, Reply::Sessions(result))
        });
    }
}

pub(super) async fn workspace_list(
    command: AgentCommand,
    cwd: std::path::PathBuf,
) -> Result<Vec<acp::SessionInfo>, AcpError> {
    let (connection, _events) = AgentConnection::connect(command, &App::client_options())
        .await
        .map_err(|e| AcpError::new(AcpError::INTERNAL_ERROR, e.to_string()))?;
    let result = sessions::list(&connection, cwd).await;
    connection.shutdown().await;
    result
}

async fn prepare(
    command: AgentCommand,
    start: Start,
    cwd: std::path::PathBuf,
    leaving: Option<acp::SessionId>,
) -> Result<Prepared, String> {
    let (connection, mut receiver) = AgentConnection::connect(command, &App::client_options())
        .await
        .map_err(|e| e.to_string())?;
    let session = match start {
        Start::Reopen(info) => {
            let host = connection.caps().host_session();
            let request = sessions::load_request(&info, cwd, Vec::new(), host, leaving.as_ref());
            let load = connection
                .load_session(request)
                .map_err(|e| e.to_string())?;
            let mut session = Session::new(info.session_id);
            session.set_title(info.title);
            session.load_started(load);
            loop {
                let event = receiver
                    .recv()
                    .await
                    .ok_or("Host disconnected during replay")?;
                let done = matches!(&event,AgentEvent::LoadFinished{load_id,..} if *load_id==load);
                if let AgentEvent::LoadFinished {
                    result: Err(error), ..
                } = &event
                {
                    return Err(error.to_string());
                }
                if let AgentEvent::Exited { reason, .. } = &event {
                    return Err(reason.clone());
                }
                if !session.apply(event).is_empty() {
                    return Err("Unexpected request during replay".into());
                }
                if done {
                    break;
                }
            }
            session
        }
        Start::New => {
            let mut request = acp::NewSessionRequest::new(cwd);
            if connection.caps().host_session() {
                request.meta = sessions::leaving_meta(leaving.as_ref());
            }
            let response = connection
                .new_session(request)
                .await
                .map_err(|e| e.to_string())?;
            let mut session = Session::new(response.session_id);
            if let Some(modes) = response.modes {
                session.set_modes(modes);
            }
            if let Some(options) = response.config_options {
                session.set_config_options(options);
            }
            session
        }
        _ => return Err("No conversation selected".into()),
    };
    Ok(Prepared {
        connection,
        receiver,
        session,
    })
}

async fn request(
    connection: &AgentConnection,
    leave: Leave,
    status: &HostStatus,
) -> Result<(), AcpError> {
    let Some(generation) = &status.generation else {
        return Err(AcpError::new(-32090, "No active generation"));
    };
    let mut params = json!({"sessionId": status.session_id,"generation":generation,"operationId":operation_id()});
    if leave == Leave::Detach {
        connection.ext_request(DETACH, params).await?;
        return Ok(());
    }
    let Some(task) = &status.active_task_id else {
        return Err(AcpError::new(-32090, "The task has changed"));
    };
    params["taskId"] = Value::String(task.clone());
    let (method, expected) = if leave == Leave::Stop {
        (STOP, "stopping")
    } else {
        (BACKGROUND, "background")
    };
    let answer = connection.ext_request(method, params).await?;
    if answer["taskId"].as_str() != Some(task) || answer["disposition"].as_str() != Some(expected) {
        return Err(AcpError::new(
            AcpError::INTERNAL_ERROR,
            "No matching task confirmation",
        ));
    }
    Ok(())
}

fn operation_id() -> String {
    static NEXT: AtomicU64 = AtomicU64::new(0);
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |t| t.as_nanos());
    let n = NEXT.fetch_add(1, Ordering::Relaxed);
    format!("op-{}-{nanos:x}-{n}", std::process::id())
}

impl App {
    pub(super) fn rename(&mut self, title: &str, now: Instant) {
        let Some(connection) = self.connection.clone() else {
            return;
        };
        let Some(status) = self.snapshot() else {
            return self.warn("Waiting for Host status", now);
        };
        let title = title.trim().to_string();
        if title.is_empty() {
            return self.warn("Use /rename <title>", now);
        }
        let id = status.session_id.clone();
        let params = json!({"sessionId":id, "generation":status.generation, "title":title, "operationId":operation_id()});
        self.spawn(async move {
            let response = connection
                .ext_request("_com.subagent/session/rename", params)
                .await;
            Task::Then(Box::new(move |app, now| {
                if app.session.as_ref().is_some_and(|s| s.session_id() == &id) {
                    match response {
                        Ok(_) => app.say("Conversation renamed", theme::OK, now, HINT_TIME),
                        Err(error) => app.warn(
                            format!("Could not rename: {}", one_line(&error.message)),
                            now,
                        ),
                    }
                }
            }))
        });
    }
}
