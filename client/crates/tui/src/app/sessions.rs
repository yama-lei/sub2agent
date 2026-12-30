//! Opening, reopening and leaving conversations.

use std::time::Instant;

use acp_client::{AcpError, AgentEvent, schema as acp};
use sub_core::{NoticeLevel, Phase, Queued, Session};

use super::{App, HINT_TIME, Stage, Task};
use crate::commands;
use crate::page::{Page, Reply};
use crate::sessions::{self, Start};
use crate::theme;
use crate::transcript::Transcript;

/// The conversation to return to if the next one cannot be opened.
pub struct Previous {
    session: Session,
    transcript: Transcript,
}

impl App {
    /// Goes for a conversation as `start` says.
    pub fn begin(&mut self, start: Start, now: Instant) {
        let Some(connection) = self.connection.clone() else {
            return;
        };
        self.start = start.clone();
        match start {
            Start::New => {
                self.set_aside(now);
                let mut request = acp::NewSessionRequest::new(self.cwd.clone())
                    .additional_directories(self.dirs.clone());
                if connection.caps().host_session() {
                    let leaving = self.previous.as_ref().map(|p| p.session.session_id());
                    request.meta = sessions::leaving_meta(leaving);
                }
                self.opening(now, async move {
                    Task::Opened(connection.new_session(request).await)
                });
            }
            Start::Reopen(session) => self.reopen(*session, now),
            Start::Continue | Start::Resume(_) if !commands::can_reopen(connection.caps()) => {
                self.fail("This agent cannot reopen earlier conversations.".to_string());
            }
            Start::Resume(Some(id)) if !connection.caps().list_sessions() => {
                self.reopen(acp::SessionInfo::new(id, self.cwd.clone()), now);
            }
            Start::Continue | Start::Resume(_) if !connection.caps().list_sessions() => {
                self.fail("This agent cannot list earlier conversations.".to_string());
            }
            Start::Resume(None) => {
                self.stage = Stage::Choosing;
                self.choose_session("");
            }
            Start::Continue | Start::Resume(Some(_)) => {
                let cwd = self.cwd.clone();
                self.opening(now, async move {
                    Task::Listed(sessions::list(&connection, cwd).await)
                });
            }
        }
    }

    fn opening(&mut self, now: Instant, work: impl Future<Output = Task> + Send + 'static) {
        self.stage = Stage::Opening;
        self.since = now;
        self.job = Some(self.spawn(work));
    }

    /// Finds the conversation asked for on the command line.
    pub fn listed(&mut self, result: Result<Vec<acp::SessionInfo>, AcpError>, now: Instant) {
        let sessions = match result {
            Ok(sessions) => sessions,
            Err(error) => return self.not_opened(&error, now),
        };
        let start = match &self.start {
            // One made elsewhere may be running in the next terminal.
            Start::Continue => match sessions.into_iter().find(|s| !sessions::native(s)) {
                Some(newest) => Start::Reopen(Box::new(newest)),
                None => {
                    self.say(
                        "Nothing to continue in this folder: this is a new conversation",
                        theme::DIM,
                        now,
                        HINT_TIME,
                    );
                    Start::New
                }
            },
            Start::Resume(Some(wanted)) => {
                if let Some(found) = sessions::find(&sessions, wanted) {
                    Start::Reopen(Box::new(found.clone()))
                } else {
                    let wanted = wanted.clone();
                    self.stage = Stage::Choosing;
                    return self.choose_session(&wanted);
                }
            }
            _ => return,
        };
        self.begin(start, now);
    }

    /// Shows the conversations of this folder.
    pub fn choose_session(&mut self, filter: &str) {
        if self.managed() || self.connection.is_none() {
            return self.workspace_sessions(false, filter);
        }
        let Some(connection) = self.connection.clone() else {
            return;
        };
        let picker = sessions::picker(connection.caps().delete_session(), filter);
        let id = self.show_page(|id| Page::picker(id, picker));
        let cwd = self.cwd.clone();
        self.spawn(async move {
            Task::Page(id, Reply::Sessions(sessions::list(&connection, cwd).await))
        });
    }

    pub fn delete_session(&mut self, session: acp::SessionId) {
        let (Some(connection), Some(page)) = (self.connection.clone(), &self.page) else {
            return;
        };
        let id = page.id;
        self.spawn(async move {
            let result = connection.delete_session(session.clone()).await;
            Task::Page(id, Reply::Deleted(session, result))
        });
    }

    fn reopen(&mut self, info: acp::SessionInfo, now: Instant) {
        if self
            .session
            .as_ref()
            .is_some_and(|s| *s.session_id() == info.session_id)
        {
            return self.say("This conversation is open", theme::DIM, now, HINT_TIME);
        }
        self.reopen_again(info, now);
    }

    /// Opens a conversation, also the open one, as after `/add-dir`.
    pub fn reopen_again(&mut self, info: acp::SessionInfo, now: Instant) {
        let Some(connection) = self.connection.clone() else {
            return;
        };
        let request = sessions::load_request(
            &info,
            self.cwd.clone(),
            self.dirs.clone(),
            connection.caps().host_session(),
            self.session.as_ref().map(Session::session_id),
        );
        let elsewhere = sessions::open_elsewhere(&info);
        let id = info.session_id;
        self.set_aside(now);
        if elsewhere {
            self.warn(
                "This conversation may be open in another program: go on in only one of them",
                now,
            );
        }
        let mut session = Session::new(id.clone());
        session.set_title(info.title);
        self.transcript = Transcript::default();
        if connection.caps().load_session() {
            self.stage = Stage::Opening;
            self.since = now;
            match connection.load_session(request) {
                Ok(load) => {
                    session.load_started(load);
                    self.load = Some(load);
                    self.session = Some(session);
                }
                Err(error) => self.not_opened(&error, now),
            }
            return;
        }
        session.notice(
            NoticeLevel::Info,
            "The agent remembers this conversation, but cannot show its earlier messages.",
        );
        self.session = Some(session);
        let request = acp::ResumeSessionRequest::new(id, self.cwd.clone())
            .additional_directories(self.dirs.clone());
        self.opening(now, async move {
            Task::Resumed(connection.resume_session(request).await)
        });
    }

    pub fn resumed(&mut self, result: Result<acp::ResumeSessionResponse, AcpError>, now: Instant) {
        match result {
            Ok(response) => {
                if let Some(session) = &mut self.session {
                    if let Some(modes) = response.modes {
                        session.set_modes(modes);
                    }
                    if let Some(options) = response.config_options {
                        session.set_config_options(options);
                    }
                }
                self.ready(now);
            }
            Err(error) => self.not_opened(&error, now),
        }
    }

    /// The end of a load that still matters.
    pub fn load_ended(&mut self, event: &AgentEvent) -> Option<Result<(), AcpError>> {
        match event {
            AgentEvent::LoadFinished {
                load_id, result, ..
            } if self.load == Some(*load_id) => {
                self.load = None;
                Some(result.as_ref().map(|_| ()).map_err(Clone::clone))
            }
            _ => None,
        }
    }

    /// The new conversation is there: the one before is not needed any more.
    pub fn ready(&mut self, now: Instant) {
        self.stage = Stage::Open;
        self.start = Start::New;
        let open = self.session.as_ref().map(|s| s.session_id().clone());
        if let Some(previous) = self.previous.take()
            && Some(previous.session.session_id()) != open.as_ref()
        {
            self.close(previous.session.session_id().clone());
        }
        for text in std::mem::take(&mut self.waiting) {
            self.submit(text, now);
        }
    }

    /// Frees what the agent holds for a conversation; it can be reopened.
    fn close(&mut self, id: acp::SessionId) {
        if let Some(connection) = self.connection.clone()
            && connection.caps().close_session()
        {
            tokio::spawn(async move {
                // The agent may have forgotten it already.
                let _ = connection.close_session(id).await;
            });
        }
    }

    pub fn not_opened(&mut self, error: &AcpError, now: Instant) {
        if self.agent_gone() {
            return; // its last words say more
        }
        self.session = None;
        if error.is_auth_required() {
            self.stage = Stage::Login;
            return self.ask_login(error);
        }
        let message = format!("The conversation could not be opened: {error}");
        if self.restore() {
            self.warn(message, now);
        } else {
            self.fail(message);
        }
    }

    /// Stops and puts away the open conversation until the next one is there.
    pub(super) fn set_aside(&mut self, now: Instant) {
        self.cancel_turn(now);
        // After a login the same step is taken again.
        let Some(mut session) = self.session.take() else {
            return;
        };
        // Written for the old conversation: not sent to the new one unseen.
        let texts: Vec<_> = session.take_back().iter().map(Queued::typed).collect();
        self.composer.take_back(&texts);
        self.previous = Some(Previous {
            session,
            transcript: std::mem::take(&mut self.transcript),
        });
    }

    /// Back to the conversation before; false if there was none.
    pub fn restore(&mut self) -> bool {
        let Some(previous) = self.previous.take() else {
            return false;
        };
        self.abort();
        self.load = None;
        self.early.clear();
        self.session = Some(previous.session);
        self.transcript = previous.transcript;
        self.stage = Stage::Open;
        self.start = Start::New;
        let waiting = std::mem::take(&mut self.waiting);
        let texts: Vec<_> = waiting.iter().map(Queued::typed).collect();
        self.composer.take_back(&texts);
        true
    }

    /// Keeps the conversation that was put away up to date, and returns the
    /// events that are not for it.
    pub fn for_previous(&mut self, event: AgentEvent) -> Option<AgentEvent> {
        let Some(previous) = &mut self.previous else {
            return Some(event);
        };
        let id = previous.session.session_id();
        // The same conversation opened again: the events are for the new view.
        if self.session.as_ref().is_some_and(|s| s.session_id() == id) {
            return Some(event);
        }
        let mine = match &event {
            AgentEvent::SessionUpdate(update) => update.session_id == *id,
            AgentEvent::HostStatus(status) => status.session_id == *id,
            AgentEvent::PromptFinished { session_id, .. } => session_id == id,
            _ => false,
        };
        if !mine {
            return Some(event);
        }
        // Its queue is empty, so it asks for nothing.
        let _ = previous.session.apply(event);
        None
    }

    /// Whether the agent is gone for good.
    pub fn agent_gone(&self) -> bool {
        self.phase() == Phase::Exited || self.lobby.phase() == Phase::Exited
    }

    /// What to tell the user after the interface has closed.
    pub fn farewell(&self) -> Option<crate::Ended> {
        let connection = self.connection.as_ref()?;
        let session = self.session.as_ref()?;
        let written = session
            .blocks()
            .iter()
            .any(|block| matches!(block.kind, sub_core::BlockKind::User(_)));
        (written && commands::can_reopen(connection.caps())).then(|| crate::Ended {
            session_id: session.session_id().to_string(),
            managed: self.managed(),
            background: self.background,
            title: session.title().map(crate::choices::one_line),
            agent: self.command.clone(),
        })
    }
}
