//! All state of the interface and how events change it. Nothing here waits:
//! slow work runs in tasks that report back as [`Task`] events.

mod actions;
mod agents;
mod host;
mod sessions;
mod status;
mod viewing;

use std::collections::HashMap;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::{Duration, Instant};

use acp_client::{
    AcpError, AgentCommand, AgentConnection, AgentEvent, ClientOptions, ConnectError, LoadId,
    schema as acp,
};
use crossterm::event::{
    Event, KeyCode, KeyEvent, KeyEventKind, KeyModifiers, MouseButton, MouseEvent, MouseEventKind,
};
use ratatui::buffer::Buffer;
use ratatui::layout::Rect;
use ratatui::style::Style;
use sub_core::{
    Block, BlockKind, Effect, Interaction, NoticeLevel, Phase, Queued, Session, ToolCall,
};
use sub_wire::acp::META_DRAFT;
use sub_wire::config::ConfigError;
use tokio::sync::mpsc::{UnboundedReceiver, UnboundedSender};
use tokio::task::AbortHandle;

use crate::commands::{Known, Run};
use crate::composer::{self, Composer};
use crate::dialog::{self, Answer, Auth, Dialog, Guard, Permission, Url};
use crate::form::Form;
use crate::look::{self, Look};
use crate::menu::{self, Change, Entry, Menu, Pick, Then, Typed};
use crate::modes::{Modes, Source, Switch};
use crate::outside::Outside;
use crate::page::{Action, Page, Reply};
use crate::questions::Questions;
use crate::select::Selection;
use crate::sessions::Start;
use crate::shell::Running;
use crate::theme;
use crate::transcript::Transcript;
use sessions::Previous;

pub use agents::{AgentChoice, Agents, CloudCommand};
pub use host::Leave;
pub use viewing::Reading;

mod complete;
mod input;
pub use input::InputTask;

/// How long a second Ctrl+C or Esc counts as "again".
const AGAIN: Duration = Duration::from_secs(2);
const CTRL_D_AGAIN: Duration = Duration::from_millis(800);
const HINT_TIME: Duration = Duration::from_secs(6);
const SPINNER_STEP: Duration = Duration::from_millis(120);
const WHEEL_ROWS: isize = 3;
/// Consoles without bracketed paste deliver it as keys this close together.
const PASTE_GAP: Duration = Duration::from_millis(5);

/// Results of background work.
pub enum Task {
    Prepared(Arc<AgentCommand>, Result<Box<host::Prepared>, String>),
    Connected(Result<(Arc<AgentConnection>, UnboundedReceiver<AgentEvent>), ConnectError>),
    Listed(Result<Vec<acp::SessionInfo>, AcpError>),
    Opened(Result<acp::NewSessionResponse, AcpError>),
    Resumed(Result<acp::ResumeSessionResponse, AcpError>),
    Authenticated(Result<(), AcpError>),
    /// New option values, if the agent sets its mode through an option.
    ModeSet(Result<Option<Vec<acp::SessionConfigOption>>, AcpError>),
    OptionSet(Change, Result<Vec<acp::SessionConfigOption>, AcpError>),
    /// For the page with this number.
    Page(u64, Reply),
    /// Work done elsewhere, finished here.
    Then(Finish),
    Input(input::InputTask),
}

pub type Finish = Box<dyn FnOnce(&mut App, Instant) + Send>;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Stage {
    Connecting,
    /// The agent wants a login before it opens a session.
    Login,
    /// The user looks for an earlier conversation, with none open.
    Choosing,
    Opening,
    Open,
    /// No session and no way to get one.
    Failed,
    /// Started without an agent; none chosen yet.
    Picking,
}

pub struct OpenDialog {
    pub dialog: Dialog,
    pub guard: Guard,
    pub scroll: usize,
}

impl OpenDialog {
    fn new(dialog: Dialog) -> Self {
        Self {
            dialog,
            guard: Guard::default(),
            scroll: 0,
        }
    }
}

pub struct Hint {
    pub text: String,
    pub style: Style,
    until: Instant,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Repeat {
    Quit(char),
    ClearInput,
}

/// Where things were drawn, for mouse clicks.
#[derive(Debug, Default)]
pub struct Places {
    pub composer: Rect,
    pub composer_scroll: usize,
    pub menu: Rect,
    /// The rows of the open page, with the item in each.
    pub page: Vec<(u16, usize)>,
    pub page_area: Rect,
    /// Rows of a question's answers, with the digit that picks each.
    pub answers: Vec<(u16, char)>,
}

pub struct App {
    pub cwd: PathBuf,
    pub command: AgentCommand,
    pub stage: Stage,
    pub since: Instant,
    /// Where the clock of the conversation starts.
    started: Instant,
    layout: sub_wire::config::TuiLayout,
    pub connection: Option<Arc<AgentConnection>>,
    pub session: Option<Session>,
    /// What [`App::begin`] is after.
    start: Start,
    previous: Option<Previous>,
    load: Option<LoadId>,
    /// Stands in until there is a session: shows errors and answers
    /// questions that belong to no session, such as those of a login.
    pub lobby: Session,
    /// Events for a session whose `session/new` answer is still on its way.
    early: Vec<AgentEvent>,
    /// Messages written before the session was open.
    pub waiting: Vec<Queued>,
    pub dialog: Option<OpenDialog>,
    /// The login dialog while a question of the agent covers it.
    covered_auth: Option<Auth>,
    pub composer: Composer,
    drafts: host::Drafts,
    pending_images: HashMap<String, Vec<crate::attach::Image>>,
    pub menu: Menu,
    pub page: Option<Page>,
    pages: u64,
    pub transcript: Transcript,
    pub switch: Switch,
    pub hint: Option<Hint>,
    pub help: bool,
    again: Option<(Repeat, Instant)>,
    last_char: Option<Instant>,
    pub places: Places,
    tasks: UnboundedSender<Task>,
    job: Option<AbortHandle>,
    pub quit: bool,
    /// Repaint every cell, in case something else wrote on the screen.
    pub redraw: bool,
    pub composer_scroll: usize,
    pub selection: Selection,
    /// The last frame, for what the mouse selects.
    pub screen: Buffer,
    /// Text for the clipboard, sent before the next frame.
    pub copy: Option<String>,
    pub reading: Option<Reading>,
    /// The checklist by the composer, once Ctrl+T said otherwise than
    /// [`App::auto_plan`].
    show_plan: Option<bool>,
    /// What `/theme` chose, and what is drawn: `NO_COLOR` may differ.
    pub chosen_look: Look,
    pub look: Look,
    /// Folders added with `/add-dir`.
    pub dirs: Vec<PathBuf>,
    /// Whether the agent was busy, and asking, when last looked.
    watched: (bool, bool),
    /// The terminal said it lost the focus.
    pub away: bool,
    pub notify: Option<bool>,
    /// What `/agent` offers.
    pub agents: Agents,
    /// A conversation from another agent, sent with the next message.
    handover: Option<String>,
    /// The user's command that runs, and how many were started.
    shell: Option<Running>,
    shells: u64,
    /// Another program wants the terminal for a while.
    pub outside: Option<Outside>,
    /// Ctrl+X was pressed; a second key follows.
    chord: bool,
    /// The draft that Alt+P put aside for the list of models.
    model_draft: Option<String>,
    /// Files for `@` and the entries last found.
    files: complete::Files,
    /// Ctrl+R is searching the history.
    pub search: Option<crate::search::Search>,
    /// Vim keys, when switched on.
    pub vim: Option<crate::vim::Vim>,
    /// The page of the exit dialog, while it is open.
    leaving: Option<host::Decision>,
    /// A permission stays unanswered while the user browses sessions.
    session_picker: Option<u64>,
    /// Keep an in-progress target separate from the source until ready.
    preparing: Option<Arc<AgentCommand>>,
    /// Unlike a connection attempt this request changes Host state.
    confirming: bool,
    background: bool,
}

impl App {
    pub fn new(
        command: AgentCommand,
        cwd: PathBuf,
        start: Start,
        tasks: UnboundedSender<Task>,
        now: Instant,
    ) -> Self {
        let prefs = sub_wire::config::default_client_path()
            .and_then(|path| sub_wire::config::load_client(&path))
            .map(|c| c.tui)
            .unwrap_or_default();
        let chosen_look = match prefs.theme {
            Some(sub_wire::config::TuiTheme::Light) => Look::Light,
            Some(sub_wire::config::TuiTheme::Dark) => Look::Dark,
            Some(sub_wire::config::TuiTheme::Plain) => Look::Plain,
            None => look::saved(),
        };
        let history = crate::history::state_dir().map(|dir| dir.join("history.jsonl"));
        Self {
            composer: Composer::new(cwd.clone(), history),
            drafts: host::Drafts::default(),
            pending_images: HashMap::new(),
            cwd,
            command,
            stage: Stage::Connecting,
            since: now,
            started: now,
            layout: prefs.layout.unwrap_or_default(),
            connection: None,
            session: None,
            start,
            previous: None,
            load: None,
            lobby: Session::new(acp::SessionId::new("")),
            early: Vec::new(),
            waiting: Vec::new(),
            dialog: None,
            covered_auth: None,
            menu: Menu::default(),
            page: None,
            pages: 0,
            transcript: Transcript::default(),
            switch: Switch::default(),
            hint: None,
            help: false,
            again: None,
            last_char: None,
            places: Places::default(),
            tasks,
            job: None,
            quit: false,
            redraw: false,
            composer_scroll: 0,
            selection: Selection::default(),
            screen: Buffer::empty(Rect::ZERO),
            copy: None,
            reading: None,
            show_plan: None,
            chosen_look,
            look: look::current(chosen_look),
            dirs: Vec::new(),
            watched: (false, false),
            away: false,
            notify: prefs.notify,
            agents: Agents::default(),
            handover: None,
            shell: None,
            shells: 0,
            outside: None,
            chord: false,
            model_draft: None,
            files: complete::Files::default(),
            search: None,
            vim: crate::vim::Ui::load().vim.then(crate::vim::Vim::default),
            leaving: None,
            session_picker: None,
            preparing: None,
            confirming: false,
            background: false,
        }
    }

    /// Runs `work` in the background; its result comes back as an event.
    fn spawn(&mut self, work: impl Future<Output = Task> + Send + 'static) -> AbortHandle {
        let tasks = self.tasks.clone();
        tokio::spawn(async move {
            // Nobody listens any more once the interface is closing.
            let _ = tasks.send(work.await);
        })
        .abort_handle()
    }

    fn client_options() -> ClientOptions {
        ClientOptions {
            name: "sub".to_string(),
            title: Some("sub".to_string()),
            version: option_env!("SUB2AGENT_VERSION")
                .unwrap_or("dev")
                .to_string(),
            terminal_auth: false,
        }
    }

    pub fn connect(&mut self) {
        let command = self.command.clone();
        let options = Self::client_options();
        let job = self.spawn(async move {
            Task::Connected(AgentConnection::connect(command, &options).await)
        });
        self.job = Some(job);
    }

    /// Stops background work that a quit must not wait for.
    pub fn abort(&mut self) {
        if let Some(job) = self.job.take() {
            job.abort();
        }
    }

    pub fn blocks(&self) -> &[Block] {
        self.session.as_ref().unwrap_or(&self.lobby).blocks()
    }

    pub fn phase(&self) -> Phase {
        self.session.as_ref().map_or(Phase::Idle, Session::phase)
    }

    pub fn agent_name(&self) -> String {
        self.connection
            .as_ref()
            .and_then(|connection| connection.caps().agent_name().map(str::to_string))
            .unwrap_or_else(|| match self.command.command.as_str() {
                "" => "no agent yet".to_string(),
                command => command.to_string(),
            })
    }

    pub fn queued(&self) -> &[Queued] {
        match &self.session {
            Some(session) if self.stage == Stage::Open => session.queue(),
            _ => &self.waiting,
        }
    }

    /// Whether something moves on the screen without events.
    pub fn busy(&self) -> bool {
        matches!(self.stage, Stage::Connecting | Stage::Opening)
            || self.shell.is_some()
            || matches!(self.phase(), Phase::Running | Phase::Cancelling)
    }

    /// When the screen changes next by itself.
    pub fn wake_at(&self, now: Instant) -> Option<Instant> {
        let guard = self
            .dialog
            .as_ref()
            .and_then(|open| open.guard.opens())
            .filter(|at| *at > now);
        [
            self.busy().then(|| now + SPINNER_STEP),
            self.hint.as_ref().map(|hint| hint.until),
            guard,
        ]
        .into_iter()
        .flatten()
        .min()
    }

    /// The clock that tool calls are timed with.
    fn clock(&self, now: Instant) -> u64 {
        let passed = now.saturating_duration_since(self.started).as_millis();
        u64::try_from(passed).unwrap_or(u64::MAX)
    }

    pub fn scene(&self, now: Instant) -> crate::cards::Scene {
        crate::cards::Scene {
            layout: self.layout,
            now: self.clock(now),
            cwd: self.cwd.display().to_string(),
        }
    }

    pub fn shows_plan(&self) -> bool {
        self.show_plan.unwrap_or_else(|| self.auto_plan())
    }

    /// While the agent works on its checklist, it shows by itself.
    fn auto_plan(&self) -> bool {
        self.phase() != Phase::Idle
            && self
                .live_steps()
                .is_some_and(|steps| steps.iter().any(|step| !step.over()))
    }

    /// The checklist of the running turn.
    pub fn live_steps(&self) -> Option<&[sub_core::Step]> {
        let steps = self.session.as_ref()?.steps()?;
        (self.phase() != Phase::Idle && !steps.is_empty()).then_some(steps)
    }

    pub fn spinner_frame(&self, now: Instant) -> usize {
        let steps =
            now.saturating_duration_since(self.since).as_millis() / SPINNER_STEP.as_millis();
        usize::try_from(steps).unwrap_or(0)
    }

    pub fn expire(&mut self, now: Instant) {
        self.hint.take_if(|hint| now >= hint.until);
        self.leave_when_over(now);
    }

    fn say(&mut self, text: impl Into<String>, style: Style, now: Instant, time: Duration) {
        self.hint = Some(Hint {
            text: text.into(),
            style,
            until: now + time,
        });
    }

    fn warn(&mut self, text: impl Into<String>, now: Instant) {
        self.say(text, theme::WARN, now, HINT_TIME);
    }

    // ---- results of background work -------------------------------------

    /// Returns the agent's event stream once there is one.
    pub fn task(&mut self, task: Task, now: Instant) -> Option<UnboundedReceiver<AgentEvent>> {
        let mut events = None;
        match task {
            Task::Prepared(attempt, result) => {
                if self
                    .preparing
                    .as_ref()
                    .is_some_and(|active| Arc::ptr_eq(&attempt, active))
                {
                    self.preparing = None;
                    match result {
                        Ok(prepared) => events = Some(self.prepared(*prepared, now)),
                        Err(why) => self.switch_failed(
                            format!("Could not switch: {}", crate::choices::one_line(&why)),
                            now,
                        ),
                    }
                }
            }
            Task::Connected(Ok((connection, receiver))) => {
                // After `/agent`: its events stop with the receiver replaced.
                if let Some(old) = self.connection.replace(connection) {
                    tokio::spawn(async move { old.shutdown().await });
                }
                events = Some(receiver);
                self.begin(self.start.clone(), now);
            }
            Task::Connected(Err(error)) => self.fail(error.to_string()),
            Task::Opened(Ok(response)) => self.opened(response, now),
            Task::Opened(Err(error)) => self.not_opened(&error, now),
            Task::Listed(result) => self.listed(result, now),
            Task::Resumed(result) => self.resumed(result, now),
            Task::Authenticated(result) => self.authenticated(result, now),
            Task::ModeSet(result) => self.mode_set(result, now),
            Task::Page(id, answer) => {
                let open = self.session.as_ref().map(Session::session_id);
                if let Some(page) = self.page.as_mut().filter(|page| page.id == id) {
                    page.answer(answer, open);
                    self.page_work(now);
                }
            }
            Task::OptionSet(change, result) => self.option_set(&change, result, now),
            Task::Then(finish) => finish(self, now),
            Task::Input(task) => self.input_task(task, now),
        }
        self.sync_dialog(now);
        events
    }

    fn fail(&mut self, message: String) {
        // The agent's exit may already have told the reason.
        if self.stage != Stage::Failed {
            self.stage = Stage::Failed;
            self.lobby.notice(NoticeLevel::Error, message);
        }
    }

    fn opened(&mut self, response: acp::NewSessionResponse, now: Instant) {
        if self.stage == Stage::Failed {
            return;
        }
        let mut session = Session::new(response.session_id);
        if let Some(modes) = response.modes {
            session.set_modes(modes);
        }
        if let Some(options) = response.config_options {
            session.set_config_options(options);
        }
        // Block ids start over.
        self.transcript = Transcript::default();
        self.session = Some(session);
        for event in std::mem::take(&mut self.early) {
            self.agent(event, now);
        }
        self.ready(now);
    }

    fn ask_login(&mut self, error: &AcpError) {
        let Some(connection) = &self.connection else {
            return;
        };
        let methods = connection.caps().auth_methods();
        let usable = methods
            .iter()
            .any(|method| matches!(method, acp::AuthMethod::Agent(_)));
        if !usable {
            let names: Vec<_> = methods.iter().map(acp::AuthMethod::name).collect();
            let offers = if names.is_empty() {
                String::new()
            } else {
                format!(" (it offers: {})", names.join(", "))
            };
            let message = format!(
                "The agent needs a login that cannot be done here yet{offers}. \
                 Log in with the agent's own command, then start again.\n{error}"
            );
            self.restore();
            match &mut self.session {
                Some(session) => session.notice(NoticeLevel::Error, message),
                None => self.fail(message),
            }
            return;
        }
        let auth = Auth::new(self.agent_name(), methods, None);
        match &self.dialog {
            Some(open) if open.dialog.request().is_some() => self.covered_auth = Some(auth),
            _ => self.dialog = Some(OpenDialog::new(Dialog::Auth(auth))),
        }
    }

    fn auth_mut(&mut self) -> Option<&mut Auth> {
        if let Some(OpenDialog {
            dialog: Dialog::Auth(auth),
            ..
        }) = &mut self.dialog
        {
            return Some(auth);
        }
        self.covered_auth.as_mut()
    }

    fn authenticated(&mut self, result: Result<(), AcpError>, now: Instant) {
        match result {
            Ok(()) => {
                self.covered_auth = None;
                if matches!(&self.dialog, Some(open) if matches!(open.dialog, Dialog::Auth(_))) {
                    self.dialog = None;
                }
                if self.stage == Stage::Login {
                    self.begin(self.start.clone(), now);
                } else {
                    self.say(
                        "Logged in. Press ↑ to get your message back.",
                        theme::OK,
                        now,
                        HINT_TIME,
                    );
                }
            }
            Err(error) => {
                if let Some(auth) = self.auth_mut() {
                    auth.busy = None;
                    auth.error = Some(format!("The login failed: {error}"));
                }
            }
        }
    }

    // ---- the agent -------------------------------------------------------

    pub fn agent(&mut self, event: AgentEvent, now: Instant) {
        // The old relay may close after a background grant has already
        // returned us to the launcher. Its exit is not a new session error.
        if self.connection.is_none() {
            return;
        }
        if matches!(event, AgentEvent::HostStatus(_))
            && !self
                .connection
                .as_ref()
                .is_some_and(|c| c.caps().host_session())
        {
            return;
        }
        let Some(event) = self.for_previous(event) else {
            return;
        };
        if matches!(event, AgentEvent::Exited { .. }) {
            // Nothing will be opened any more; show what there was.
            self.restore();
        }
        if self.session.is_none() {
            self.lobby_event(event);
            self.sync_dialog(now);
            return;
        }
        if self.refuse_foreign(&event) {
            return;
        }
        let login = match &event {
            AgentEvent::PromptFinished {
                result: Err(error), ..
            } if error.is_auth_required() => Some(error.clone()),
            _ => None,
        };
        if let AgentEvent::PendingRequestResolved { id } = event {
            let _ = self.lobby.apply(AgentEvent::PendingRequestResolved { id });
        }
        if let AgentEvent::PromptFinished {
            result: Ok(response),
            ..
        } = &event
            && let Some(draft) = response.meta.as_ref().and_then(|m| m.get(META_DRAFT))
        {
            self.composer.suggest(draft.as_str().unwrap_or_default());
        }
        let loaded = self.load_ended(&event);
        if let Some(Err(error)) = loaded {
            self.not_opened(&error, now);
            self.sync_dialog(now);
            return;
        }
        if let AgentEvent::Exited { .. } = event {
            self.stage = Stage::Open;
            // Nobody is left to take the answers.
            self.lobby = Session::new(acp::SessionId::new(""));
        }
        let clock = self.clock(now);
        let effects = self.session.as_mut().map_or_else(Vec::new, |session| {
            session.set_time(clock);
            session.apply(event)
        });
        self.execute(effects, now);
        if loaded.is_some() {
            self.ready(now);
        }
        if let Some(error) = login {
            self.ask_login(&error);
        }
        self.sync_dialog(now);
    }

    /// Questions of a session that is not ours would stay open for ever, and
    /// the agent with them; what nobody can see is never approved.
    fn refuse_foreign(&mut self, event: &AgentEvent) -> bool {
        let (Some(session), Some(connection)) = (&mut self.session, &self.connection) else {
            return false;
        };
        match event {
            AgentEvent::PermissionRequested { id, request }
                if request.session_id != *session.session_id() =>
            {
                connection.respond_permission(*id, acp::RequestPermissionOutcome::Cancelled);
            }
            AgentEvent::ElicitationRequested { id, request }
                if matches!(
                    elicitation_scope(request),
                    Some(acp::ElicitationScope::Session(scope))
                        if scope.session_id != *session.session_id()
                ) =>
            {
                connection.respond_elicitation(
                    *id,
                    acp::CreateElicitationResponse::new(acp::ElicitationAction::Cancel),
                );
            }
            _ => return false,
        }
        session.notice(
            NoticeLevel::Warning,
            "The agent asked a question for another session; it was cancelled.",
        );
        true
    }

    /// Events before there is a session.
    fn lobby_event(&mut self, event: AgentEvent) {
        let mine = match &event {
            AgentEvent::ElicitationRequested { request, .. } => !matches!(
                elicitation_scope(request),
                Some(acp::ElicitationScope::Session(_))
            ),
            AgentEvent::PendingRequestResolved { id } => {
                // It may belong to an event still held back.
                self.early
                    .push(AgentEvent::PendingRequestResolved { id: *id });
                true
            }
            AgentEvent::ElicitationCompleted(_) => true,
            AgentEvent::Exited { .. } => {
                self.stage = Stage::Failed;
                self.dialog = None;
                self.covered_auth = None;
                true
            }
            _ => false,
        };
        if !mine {
            self.early.push(event);
            return;
        }
        let effects = self.lobby.apply(event);
        self.answer(effects);
    }

    /// Does what a session asked for.
    fn execute(&mut self, effects: Vec<Effect>, now: Instant) {
        let (Some(session), Some(connection)) = (&mut self.session, &self.connection) else {
            return;
        };
        let mut answers = Vec::new();
        let mut commands = Vec::new();
        for effect in effects {
            match effect {
                Effect::Prompt(mut message) => {
                    self.since = now;
                    // The Host echoes the visible prompt, not this context.
                    // Attach it only after the session has recorded its echo.
                    let text = message.text.trim_start();
                    if !text.is_empty()
                        && !text.starts_with('/')
                        && let Some(notes) = self.handover.take()
                    {
                        let context = acp::TextContent::new(notes).annotations(
                            acp::Annotations::new().audience(vec![acp::Role::Assistant]),
                        );
                        message.content.insert(0, acp::ContentBlock::Text(context));
                    }
                    let request =
                        acp::PromptRequest::new(session.session_id().clone(), message.content);
                    match connection.prompt(request) {
                        Ok(id) => session.prompt_sent(id),
                        Err(error) => session.prompt_failed(&error.to_string()),
                    }
                }
                Effect::Cancel => {
                    if let Err(error) = connection.cancel(session.session_id()) {
                        session.notice(
                            NoticeLevel::Error,
                            format!("The turn could not be cancelled: {error}"),
                        );
                    }
                }
                Effect::Return(text) => self.composer.take_back(&[text]),
                Effect::Shell(command) => commands.push(command),
                answer => answers.push(answer),
            }
        }
        self.answer(answers);
        for command in commands {
            self.run_shell(&command, now);
        }
    }

    fn answer(&self, effects: Vec<Effect>) {
        let Some(connection) = &self.connection else {
            return;
        };
        for effect in effects {
            // An answer that comes too late has nobody waiting for it.
            match effect {
                Effect::AnswerPermission { id, outcome } => {
                    connection.respond_permission(id, outcome);
                }
                Effect::AnswerElicitation { id, response } => {
                    connection.respond_elicitation(id, response);
                }
                Effect::Prompt(_) | Effect::Shell(_) | Effect::Cancel | Effect::Return(_) => {}
            }
        }
    }

    // ---- dialogs ---------------------------------------------------------

    /// Shows the oldest open question, or none.
    fn sync_dialog(&mut self, now: Instant) {
        if self.leaving.is_some()
            || self.transitioning()
            || self
                .page
                .as_ref()
                .is_some_and(|p| Some(p.id) == self.session_picker)
        {
            return;
        }
        loop {
            let question = self
                .lobby
                .interaction()
                .or_else(|| self.session.as_ref().and_then(Session::interaction));
            let wanted = question.map(|question| match question {
                Interaction::Permission { id, .. } | Interaction::Elicitation { id, .. } => *id,
            });
            let shown = self.dialog.as_ref().and_then(|open| open.dialog.request());
            if wanted == shown {
                return;
            }
            if let Some(OpenDialog {
                dialog: Dialog::Auth(auth),
                ..
            }) = self.dialog.take()
            {
                self.covered_auth = Some(auth);
            }
            let Some(question) = question else {
                self.dialog = self
                    .covered_auth
                    .take()
                    .map(|auth| OpenDialog::new(Dialog::Auth(auth)));
                return;
            };
            match self.build(question) {
                Some(dialog) => {
                    self.dialog = Some(OpenDialog::new(dialog));
                    return;
                }
                // What cannot be shown must not be answered for the user.
                None => {
                    if let Some(id) = wanted {
                        self.answer_question(id, acp::ElicitationAction::Cancel, now);
                        self.warn("A question that cannot be shown safely was cancelled", now);
                    }
                }
            }
        }
    }

    fn build(&self, question: &Interaction) -> Option<Dialog> {
        match question {
            Interaction::Permission { id, request } => {
                let call = self.tool_call(&request.tool_call);
                Some(Dialog::Permission(Box::new(Permission::new(
                    *id,
                    call,
                    &request.options,
                ))))
            }
            Interaction::Elicitation { id, request } => match &request.mode {
                acp::ElicitationMode::Form(form) => {
                    let (message, schema) = (&request.message, &form.requested_schema);
                    Questions::new(*id, message, schema)
                        .map(|questions| Dialog::Questions(Box::new(questions)))
                        .or_else(|| Form::new(*id, message, schema).map(Dialog::Form))
                }
                acp::ElicitationMode::Url(url) => {
                    Url::new(*id, &request.message, &url.url).map(Dialog::Url)
                }
                _ => None,
            },
        }
    }

    /// The session merged the request into the call's block already.
    fn tool_call(&self, update: &acp::ToolCallUpdate) -> ToolCall {
        let id = update.tool_call_id.to_string();
        self.blocks()
            .iter()
            .rev()
            .find_map(|block| match &block.kind {
                BlockKind::Tool(call) => call.find(&id).cloned(),
                _ => None,
            })
            .unwrap_or_else(|| ToolCall {
                title: update.fields.title.clone().unwrap_or_default(),
                kind: update.fields.kind.unwrap_or_default(),
                raw_input: update.fields.raw_input.clone(),
                ..ToolCall::new(id)
            })
    }

    fn answer_question(
        &mut self,
        id: acp_client::PendingRequestId,
        action: acp::ElicitationAction,
        now: Instant,
    ) {
        let response = acp::CreateElicitationResponse::new(action);
        let effects = self.lobby.answer_elicitation(id, response.clone());
        self.answer(effects);
        if let Some(session) = &mut self.session {
            let effects = session.answer_elicitation(id, response);
            self.execute(effects, now);
        }
    }

    fn answered(&mut self, answer: Answer, now: Instant) {
        let clock = self.clock(now);
        if let Some(session) = &mut self.session {
            session.set_time(clock);
        }
        let request = self.dialog.as_ref().and_then(|open| open.dialog.request());
        match (answer, request) {
            (Answer::Permission(option), Some(id)) => {
                if let Some(session) = &mut self.session {
                    let effects = session.answer_permission(id, Some(&option));
                    self.execute(effects, now);
                }
            }
            (Answer::Elicitation(action), Some(id)) => self.answer_question(id, action, now),
            (Answer::OpenUrl(url), Some(id)) => match crate::browser::open(&url) {
                Ok(()) => self.answer_question(id, dialog::accept_url(), now),
                Err(error) => self.warn(
                    format!("No browser could be opened ({error}); open the address yourself"),
                    now,
                ),
            },
            (Answer::Authenticate(method), _) => {
                if let Some(connection) = self.connection.clone() {
                    let job = self.spawn(async move {
                        Task::Authenticated(connection.authenticate(method).await)
                    });
                    self.job = Some(job);
                }
            }
            _ => {}
        }
        self.sync_dialog(now);
    }

    fn escape_dialog(&mut self, now: Instant) {
        let Some(open) = &mut self.dialog else {
            return;
        };
        match &mut open.dialog {
            Dialog::Permission(_) => {
                let id = open.dialog.request();
                self.cancel_turn(now);
                // Without a running turn, only the question itself goes away.
                if let Some(session) = &mut self.session
                    && let Some(id) = id
                {
                    let effects = session.answer_permission(id, None);
                    self.execute(effects, now);
                }
            }
            Dialog::Form(_) | Dialog::Questions(_) | Dialog::Url(_) => {
                if let Some(id) = open.dialog.request() {
                    self.answer_question(id, acp::ElicitationAction::Cancel, now);
                }
            }
            Dialog::Auth(auth) => {
                if auth.busy.take().is_some() {
                    self.abort();
                } else if self.session.is_some() || self.restore() {
                    self.dialog = None;
                }
            }
        }
        self.sync_dialog(now);
    }

    // ---- the user --------------------------------------------------------

    pub fn input(&mut self, event: Event, now: Instant) {
        match event {
            Event::Key(key) if key.kind != KeyEventKind::Release => self.key(key, now),
            Event::Paste(text) => match &mut self.dialog {
                Some(open) if open.guard.open(now) => open.dialog.paste(&text),
                Some(open) => {
                    // It may be a key meant for the page underneath.
                    if open.guard.key_for_draft(now) && self.page.is_none() {
                        self.composer.editor.insert(&text);
                    }
                }
                None => match &mut self.page {
                    Some(page) => page.paste(&text),
                    None if self.reading.is_some() => {
                        if let Some(query) = self.reading.as_mut().and_then(|r| r.typing.as_mut()) {
                            query.push_str(&crate::editor::clean(&text).replace('\n', " "));
                        }
                    }
                    None => self.paste(&text, now),
                },
            },
            Event::Resize(..) => {
                // More input can arrive in this batch, before the repaint.
                self.places = Places::default();
                self.selection.clear();
                if let Some(open) = &mut self.dialog {
                    open.guard.resized();
                }
            }
            Event::Mouse(mouse) => self.mouse(mouse, now),
            Event::FocusLost => self.away = true,
            Event::FocusGained => self.away = false,
            _ => {}
        }
    }

    fn mouse(&mut self, mouse: MouseEvent, now: Instant) {
        let rows = match mouse.kind {
            MouseEventKind::ScrollUp => -WHEEL_ROWS,
            MouseEventKind::ScrollDown => WHEEL_ROWS,
            MouseEventKind::Drag(MouseButton::Left) => {
                self.selection
                    .drag(ratatui::layout::Position::new(mouse.column, mouse.row));
                return;
            }
            MouseEventKind::Up(MouseButton::Left) => return self.release(&mouse, now),
            MouseEventKind::Down(MouseButton::Left) => {
                self.selection.clear();
                let (column, row) = (mouse.column, mouse.row);
                if let Some(page) = &mut self.page
                    && self.dialog.is_none()
                {
                    if let Some((_, at)) = self.places.page.iter().find(|(y, _)| *y == row)
                        && self.places.page_area.contains((column, row).into())
                    {
                        page.click(*at);
                        self.page_work(now);
                    }
                    return;
                }
                if self.places.menu.contains((column, row).into()) {
                    let at = usize::from(row - self.places.menu.y) + self.menu.scroll;
                    if let Some((entries, _)) = self.menu_entries()
                        && let Some(entry) = entries.into_iter().nth(at)
                    {
                        self.pick(entry, now);
                    }
                    return;
                }
                return self.press(&mouse, now);
            }
            _ => return,
        };
        // What was selected moves away.
        self.selection.clear();
        if self.page.is_some() && self.dialog.is_none() {
            return self.scroll(rows);
        }
        // Over the conversation the wheel scrolls it, even under a dialog.
        if self.transcript.covers(mouse.column, mouse.row) {
            self.transcript.scroll(rows);
        } else {
            self.scroll(rows);
        }
    }

    fn scroll(&mut self, rows: isize) {
        match &mut self.dialog {
            Some(open) => open.scroll = open.scroll.saturating_add_signed(rows),
            None => match &mut self.page {
                Some(page) => page.wheel(rows),
                None => self.transcript.scroll(rows),
            },
        }
    }

    fn key(&mut self, key: KeyEvent, now: Instant) {
        if self.search.is_some() {
            return self.search_key(&key);
        }
        if self.reading.is_some() && self.dialog.is_none() && self.page.is_none() {
            self.selection.clear();
            return self.reading_key(key);
        }
        let Some(key) = self.vim_key(key) else {
            return;
        };
        let ctrl = key.modifiers.contains(KeyModifiers::CONTROL);
        self.selection.clear();
        match key.code {
            KeyCode::Char('s')
                if key.modifiers == KeyModifiers::ALT
                    && self
                        .dialog
                        .as_ref()
                        .is_none_or(|open| matches!(open.dialog, Dialog::Permission(_)))
                    && self.leaving.is_none()
                    && !self.transitioning()
                    && (self.page.is_none()
                        || self.stage == Stage::Picking
                            && self.page.as_ref().is_some_and(|page| !page.is_settings()))
                    && (self.managed() || self.stage == Stage::Picking) =>
            {
                return self.workspace_sessions(false, "");
            }
            KeyCode::Char('c') if ctrl => return self.interrupt(now),
            KeyCode::Char('d')
                if ctrl
                    && (self.composer.editor.is_empty() || self.dialog.is_some())
                    && self.page.is_none() =>
            {
                return self.quit_on_repeat('d', now);
            }
            KeyCode::Char('l') if ctrl => {
                self.redraw = true;
                return;
            }
            KeyCode::PageUp | KeyCode::PageDown => {
                let direction = if key.code == KeyCode::PageUp { -1 } else { 1 };
                if let Some(open) = &mut self.dialog {
                    open.scroll = open.scroll.saturating_add_signed(direction * 8);
                } else if let Some(page) = &mut self.page {
                    page.key(&key);
                } else {
                    self.transcript.page(direction);
                }
                return;
            }
            KeyCode::Home if ctrl => return self.transcript.show_top(),
            KeyCode::End if ctrl => return self.transcript.follow(),
            KeyCode::Esc => return self.escape(now),
            _ => {}
        }
        // Any other key means the user goes on working.
        self.again = None;
        if self.dialog.is_some() {
            self.dialog_key(key, now);
        } else if let Some(page) = &mut self.page {
            page.key(&key);
            self.page_work(now);
        } else {
            self.composer_key(key, now);
        }
    }

    fn dialog_key(&mut self, key: KeyEvent, now: Instant) {
        let Some(open) = &mut self.dialog else {
            return;
        };
        if open.guard.open(now) {
            if let Some(answer) = open.dialog.key(&key) {
                self.answered(answer, now);
            }
            return;
        }
        if !open.guard.key_for_draft(now) {
            return;
        }
        // Still typing the next message: it goes where it was meant to go.
        // A lone digit is rather an early answer, which must be repeated.
        let digit = matches!(key.code, KeyCode::Char('0'..='9'));
        if self.page.is_some() {
            // It was typed for the page, perhaps a password.
        } else if !digit || !self.composer.editor.is_empty() {
            composer::edit(&mut self.composer.editor, &key);
        }
    }

    fn composer_key(&mut self, key: KeyEvent, now: Instant) {
        let width = self.places.composer.width;
        let empty = self.composer.editor.is_empty();
        let pasting = cfg!(windows)
            && self
                .last_char
                .is_some_and(|last| now.duration_since(last) < PASTE_GAP);
        self.last_char = matches!(key.code, KeyCode::Char(_) | KeyCode::Enter).then_some(now);
        if self.help {
            self.help = false;
            if key.code == KeyCode::Char('?') {
                return;
            }
        }
        if self.input_key(&key, now) {
            self.restore_model_draft();
            return;
        }
        if self.menu_key(&key) {
            return;
        }
        match key.code {
            _ if composer::is_newline(&key) => self.composer.editor.insert("\n"),
            KeyCode::Enter if pasting => self.composer.editor.insert("\n"),
            KeyCode::Enter => {
                if self.composer.editor.backslash_newline() {
                } else if let Some((mut entries, at)) = self.menu_entries()
                    && at < entries.len()
                {
                    self.pick(entries.swap_remove(at), now);
                } else {
                    self.send(now);
                }
            }
            KeyCode::BackTab => self.cycle_mode(now),
            KeyCode::Char('o') if key.modifiers == KeyModifiers::CONTROL => self.start_reading(),
            KeyCode::Char('t') if key.modifiers == KeyModifiers::CONTROL => {
                let show = !self.shows_plan();
                self.show_plan = (show != self.auto_plan()).then_some(show);
            }
            KeyCode::Char('?') if empty && !self.composer.shell => self.help = true,
            KeyCode::End if empty => self.transcript.follow(),
            KeyCode::Up if !self.queued().is_empty() => {
                if !self.composer.editor.up(width) {
                    self.take_back();
                }
            }
            KeyCode::Up | KeyCode::Down => self.composer.vertical(key.code, width),
            _ => {
                composer::edit(&mut self.composer.editor, &key);
            }
        }
        self.restore_model_draft();
    }

    fn open_page(&mut self, open: fn(u64) -> Result<Page, ConfigError>, now: Instant) {
        self.pages += 1;
        match open(self.pages) {
            Ok(page) => {
                self.page = Some(page);
                self.page_work(now);
            }
            Err(error) => self.warn(error.to_string(), now),
        }
    }

    /// Opens a page and returns its number.
    fn show_page(&mut self, open: impl FnOnce(u64) -> Page) -> u64 {
        self.pages += 1;
        self.page = Some(open(self.pages));
        self.pages
    }

    fn close_page(&mut self, now: Instant) {
        let session_picker = self
            .session_picker
            .take()
            .is_some_and(|id| self.page.as_ref().is_some_and(|p| p.id == id));
        let edited = self.page.take().is_some_and(|p| p.is_settings());
        if session_picker {
            self.sync_dialog(now);
            if self.stage == Stage::Picking || self.stage == Stage::Choosing {
                self.pick_first_agent(now);
            }
            return;
        }
        if edited {
            self.agents.refresh();
            if std::mem::take(&mut self.agents.connecting) && self.stage == Stage::Picking {
                return self.choose_agent();
            }
        }
        if self.leaving.take().is_some() {
            self.sync_dialog(now);
            return;
        }
        if self.stage == Stage::Choosing && self.managed() {
            return self.pick_first_agent(now);
        }
        if self.stage == Stage::Choosing {
            self.begin(Start::New, now);
        }
        if self.stage == Stage::Picking && !edited {
            self.no_agent_chosen();
        }
    }

    /// Does what the page wants after a key or an answer.
    fn page_work(&mut self, now: Instant) {
        let Some(page) = &mut self.page else {
            return;
        };
        if let Some(action) = page.action() {
            return self.act(action, now);
        }
        let id = page.id;
        for work in page.work() {
            self.spawn(async move { Task::Page(id, work.await) });
        }
    }

    fn act(&mut self, action: Action, now: Instant) {
        match action {
            Action::Reopen(session) => {
                self.session_picker = None;
                self.reopen_selected(session, now);
                self.sync_dialog(now);
            }
            Action::Delete(id) => self.delete_session(id),
            Action::Copy(text) => {
                self.page = None;
                self.copied(text, now);
            }
            Action::Save(name, text) => {
                self.page = None;
                self.save(&name, &text, now);
            }
            Action::Diff(root, path) => self.show_change(root, path),
            Action::Theme(choice) => self.set_theme(choice, now),
            Action::Agent(at, handover) => self.agent_chosen(at, handover, now),
            Action::Connect => {
                self.open_page(Page::settings, now);
                self.agents.connecting = self.page.as_ref().is_some_and(Page::is_settings);
            }
            Action::Review(at, project) => self.review_handoff(at, project, now),
            Action::Handoff(at, text) => self.confirm_handoff(at, text, now),
            Action::Leave(leave) => self.left(leave, now),
        }
    }

    pub fn known(&self) -> Known<'_> {
        Known {
            session: self.session.as_ref(),
            caps: self.connection.as_ref().map(|connection| connection.caps()),
            agents: !self.agents.is_empty() || self.stage == Stage::Picking,
            managed: self.managed()
                || self.stage == Stage::Picking
                || self.stage == Stage::Failed && self.connection.is_none(),
            handoff: self.agents.can_offer_handoff(&self.command),
        }
    }

    /// Carries out a command of our own.
    fn run(&mut self, command: Run, input: &str, now: Instant) {
        if command != Run::Exit && self.transitioning() {
            return self.warn("Waiting for the Host to confirm the switch", now);
        }
        match command {
            Run::Resume if self.managed() || self.connection.is_none() => {
                return self.workspace_sessions(false, input);
            }
            Run::Attach => return self.workspace_sessions(true, ""),
            Run::Background => return self.park_turn(now),
            Run::Rename => return self.rename(input, now),
            Run::Settings => return self.open_page(Page::settings, now),
            Run::Account => return self.open_page(Page::account, now),
            Run::Exit => return self.leave(),
            Run::Copy => return self.copy_reply(input, now),
            Run::Export => return self.export(input, now),
            Run::Help => return self.show_help(),
            Run::Diff => return self.show_changes(),
            Run::Status => return self.show_status(),
            Run::Context => return self.show_context(),
            Run::Theme => return self.choose_theme(),
            Run::Agent => return self.choose_agent(),
            Run::Handoff => return self.choose_handoff(now),
            Run::Vim => return self.toggle_vim(now),
            Run::Clear | Run::Resume | Run::Login | Run::Logout | Run::AddDir => {}
        }
        if self.connection.is_none() || self.agent_gone() {
            return self.warn("The agent is not running", now);
        }
        if matches!(self.stage, Stage::Opening | Stage::Login) {
            return self.warn("A conversation is still being opened", now);
        }
        match command {
            Run::Clear => {
                self.handover = None;
                if self
                    .connection
                    .as_ref()
                    .is_some_and(|c| c.caps().host_session())
                {
                    self.navigate(
                        host::Destination::Open(self.command.clone(), Start::New),
                        now,
                    );
                } else {
                    self.begin(Start::New, now);
                }
            }
            Run::Resume => self.choose_session(input),
            Run::Login => self.login(now),
            Run::Logout => self.logout(now),
            Run::AddDir => self.add_dir(input, now),

            _ => {}
        }
    }

    fn send(&mut self, now: Instant) {
        if self.confirming {
            return self.warn("Waiting for the Host", now);
        }
        // Our own commands work without an agent, too.
        let typed = if self.composer.shell {
            Typed::Text
        } else {
            menu::typed(self.known(), self.composer.editor.text())
        };
        if let Typed::Own(command, input) = typed {
            let _ = self.composer.submit();
            return self.run(command, &input, now);
        }
        if self.stage == Stage::Picking {
            self.warn("Choose an agent with /agent or press Alt+S to resume", now);
            return;
        }
        if self.stage == Stage::Failed || self.phase() == Phase::Exited {
            self.warn("The agent is not running. Press Ctrl+C twice to quit", now);
            return;
        }
        if self.composer.editor.text().trim().is_empty() {
            if self.composer.shell || self.send_reports(now) {
                return;
            }
            // Enter lets a queue go on that an interruption has paused.
            if let Some(session) = &mut self.session {
                let effects = session.resume_queue();
                self.execute(effects, now);
            }
            return;
        }
        match typed {
            Typed::Text | Typed::Own(..) => {}
            Typed::Incomplete => {
                let text = format!("{} ", self.composer.editor.text().trim());
                self.composer.editor.set_text(&text);
                return;
            }
            Typed::Change(change) => {
                let _ = self.composer.submit();
                self.change(change);
                return;
            }
            Typed::Unknown { command } => {
                self.warn(format!("/{command} has no such value"), now);
                return;
            }
        }
        let (entry, error) = self.composer.submit();
        self.transcript.follow();
        self.submit(entry, now);
        if let Some(error) = error {
            self.warn(error, now);
        }
    }

    // ---- the list above the composer -------------------------------------

    /// The open list and the selected entry.
    pub fn menu_entries(&mut self) -> Option<(Vec<Entry>, usize)> {
        // Up and Down go on through the history there.
        if self.composer.recalled() {
            return None;
        }
        if self.composer.shell {
            return self.completion();
        }
        // `known` would borrow the menu as well.
        let known = Known {
            session: self.session.as_ref(),
            caps: self.connection.as_ref().map(|connection| connection.caps()),
            agents: !self.agents.is_empty() || self.stage == Stage::Picking,
            managed: self.managed()
                || self.stage == Stage::Picking
                || self.stage == Stage::Failed && self.connection.is_none(),
            handoff: self.agents.can_offer_handoff(&self.command),
        };
        self.menu
            .open(known, self.composer.editor.text())
            .or_else(|| self.completion())
    }

    /// Moving and completing; true if the key was for the list.
    fn menu_key(&mut self, key: &KeyEvent) -> bool {
        let ctrl = key.modifiers == KeyModifiers::CONTROL;
        let plain = key.modifiers.is_empty();
        let step = match key.code {
            KeyCode::Up if plain => Some(false),
            KeyCode::Down if plain => Some(true),
            KeyCode::Char('p') if ctrl => Some(false),
            KeyCode::Char('n') if ctrl => Some(true),
            KeyCode::Tab if plain => None,
            _ => return false,
        };
        let Some((entries, at)) = self.menu_entries() else {
            return false;
        };
        match step {
            Some(down) => {
                let last = entries.len() - 1;
                let next = match (down, at) {
                    (true, menu::NONE) => 0,
                    (false, menu::NONE) => last,
                    (true, at) if at == last => 0,
                    (true, at) => at + 1,
                    (false, 0) => last,
                    (false, at) => at - 1,
                };
                self.menu.select(&entries[next]);
            }
            None => {
                let text = match &entries[at.min(entries.len() - 1)].pick {
                    Pick::Command { name, .. } => format!("/{name} "),
                    Pick::Change(change) => format!("/{} {}", change.command, change.value),
                    Pick::Insert { range, text, drill } => {
                        let text = drill.clone().unwrap_or_else(|| format!("{text} "));
                        self.composer.editor.replace(range.clone(), &text);
                        return true;
                    }
                };
                self.composer.editor.set_text(&text);
            }
        }
        true
    }

    /// Does what an entry stands for.
    fn pick(&mut self, entry: Entry, now: Instant) {
        match entry.pick {
            Pick::Command { name, then } => {
                let text = format!("/{name}");
                // Input may be optional: the full name with Enter sends it.
                let complete = match then {
                    Then::Nothing => true,
                    Then::Input => self.composer.editor.text() == text,
                    Then::Value => false,
                };
                if complete {
                    self.composer.editor.set_text(&text);
                    self.send(now);
                } else {
                    self.composer.editor.set_text(&format!("{text} "));
                }
            }
            Pick::Change(change) => {
                let text = format!("/{} {}", change.command, change.value);
                self.composer.editor.set_text(&text);
                let _ = self.composer.submit();
                self.change(change);
            }
            Pick::Insert { range, text, .. } => {
                self.composer.editor.replace(range, &format!("{text} "));
            }
        }
    }

    /// Asks the agent to change a setting.
    fn change(&mut self, change: Change) {
        if change.is_mode {
            self.switch.choose(change.value);
            self.request_mode();
            return;
        }
        let (Some(session), Some(connection)) = (&self.session, self.connection.clone()) else {
            return;
        };
        let Source::Config(id) = change.source.clone() else {
            return;
        };
        let request = acp::SetSessionConfigOptionRequest::new(
            session.session_id().clone(),
            id,
            acp::SessionConfigOptionValue::value_id(change.value.clone()),
        );
        self.spawn(async move {
            let result = connection.set_config_option(request).await;
            Task::OptionSet(change, result.map(|response| response.config_options))
        });
    }

    fn option_set(
        &mut self,
        change: &Change,
        result: Result<Vec<acp::SessionConfigOption>, AcpError>,
        now: Instant,
    ) {
        match result {
            Ok(options) => {
                if let Some(session) = &mut self.session {
                    session.set_config_options(options);
                }
                let text = format!("Set {} to {}", change.command, change.name);
                self.say(text, theme::OK, now, HINT_TIME);
            }
            Err(error) => self.warn(
                format!("The {} was not changed: {error}", change.command),
                now,
            ),
        }
    }

    fn submit(&mut self, entry: Queued, now: Instant) {
        match &mut self.session {
            Some(session) if self.stage == Stage::Open => {
                let effects = match entry {
                    Queued::Message(message) => session.submit(message),
                    Queued::Shell(command) => session.submit_shell(command),
                };
                self.execute(effects, now);
            }
            _ => self.waiting.push(entry),
        }
    }

    fn take_back(&mut self) {
        let entries = match &mut self.session {
            Some(session) if self.stage == Stage::Open => session.take_back(),
            _ => std::mem::take(&mut self.waiting),
        };
        let texts: Vec<_> = entries.iter().map(Queued::typed).collect();
        self.composer.take_back(&texts);
    }

    fn cancel_turn(&mut self, now: Instant) {
        if let Some(session) = &mut self.session {
            let effects = session.cancel();
            self.execute(effects, now);
        }
    }

    fn escape(&mut self, now: Instant) {
        if self.cancel_switch(now) || self.confirming {
            return;
        }
        if self.dialog.is_some() {
            self.escape_dialog(now);
        } else if let Some(page) = &mut self.page {
            if page.escape() {
                self.close_page(now);
            }
        } else if self.help {
            self.help = false;
        } else if self.menu_entries().is_some() {
            self.menu.close();
            if self.model_draft.is_some() {
                self.composer.editor.set_text("");
                self.restore_model_draft();
            }
        } else if self.stop_shell() {
        } else if self.phase() == Phase::Running {
            self.cancel_turn(now);
        } else if self.stage == Stage::Opening && self.restore() {
            self.say(
                "Back to the conversation before",
                theme::DIM,
                now,
                HINT_TIME,
            );
        } else if self.composer.editor.is_empty() && self.composer.shell {
            self.composer.shell = false;
        } else if !self.composer.editor.is_empty() {
            if self.repeated(Repeat::ClearInput, now) {
                self.composer.clear();
                self.hint = None;
            } else {
                self.say("Press Esc again to clear", theme::DIM, now, AGAIN);
            }
        }
    }

    fn interrupt(&mut self, now: Instant) {
        if self.cancel_switch(now) {
            self.quit_on_repeat('c', now);
            return;
        }
        if self.again_is(Repeat::Quit('c'), now) {
            self.leave();
            return;
        }
        if self.dialog.is_some() {
            self.escape_dialog(now);
        } else if self.page.is_some() {
            self.close_page(now);
        } else if !self.composer.editor.is_empty() || self.composer.shell {
            self.composer.clear();
        } else if self.stop_shell() {
        } else if self.phase() == Phase::Running {
            self.cancel_turn(now);
        }
        self.quit_on_repeat('c', now);
    }

    fn quit_on_repeat(&mut self, letter: char, now: Instant) {
        if self.repeated(Repeat::Quit(letter), now) {
            self.leave();
        } else {
            let key = letter.to_ascii_uppercase();
            self.say(
                format!("Press Ctrl+{key} again to exit"),
                theme::DIM,
                now,
                AGAIN,
            );
        }
    }

    fn again_is(&self, what: Repeat, now: Instant) -> bool {
        let window = if what == Repeat::Quit('d') {
            CTRL_D_AGAIN
        } else {
            AGAIN
        };
        self.again
            .is_some_and(|(last, at)| last == what && now.duration_since(at) < window)
    }

    /// True for the second of two equal presses.
    fn repeated(&mut self, what: Repeat, now: Instant) -> bool {
        let second = self.again_is(what, now);
        self.again = (!second).then_some((what, now));
        second
    }

    // ---- modes -----------------------------------------------------------

    fn cycle_mode(&mut self, now: Instant) {
        match self.session.as_ref().and_then(Modes::of) {
            Some(modes) => {
                self.switch.cycle(&modes);
                self.request_mode();
            }
            None if self.session.is_some() => {
                self.say(
                    "This agent offers no modes to switch",
                    theme::DIM,
                    now,
                    HINT_TIME,
                );
            }
            None => {}
        }
    }

    fn request_mode(&mut self) {
        let (Some(session), Some(connection)) = (&self.session, self.connection.clone()) else {
            return;
        };
        let Some(modes) = Modes::of(session) else {
            return;
        };
        let Some(mode) = self.switch.request(&modes) else {
            return;
        };
        let session_id = session.session_id().clone();
        self.spawn(async move {
            Task::ModeSet(match modes.source {
                Source::Modes => connection
                    .set_mode(acp::SetSessionModeRequest::new(session_id, mode))
                    .await
                    .map(|()| None),
                Source::Config(id) => connection
                    .set_config_option(acp::SetSessionConfigOptionRequest::new(
                        session_id,
                        id,
                        acp::SessionConfigOptionValue::value_id(mode),
                    ))
                    .await
                    .map(|response| Some(response.config_options)),
            })
        });
    }

    fn mode_set(
        &mut self,
        result: Result<Option<Vec<acp::SessionConfigOption>>, AcpError>,
        now: Instant,
    ) {
        let sent = self.switch.answered(result.is_ok());
        match (result, &mut self.session) {
            (Ok(Some(options)), Some(session)) => session.set_config_options(options),
            (Ok(None), Some(session)) => {
                if let Some(mode) = sent {
                    session.set_current_mode(acp::SessionModeId::new(mode));
                }
            }
            (Err(error), _) => self.warn(format!("The mode was not changed: {error}"), now),
            _ => {}
        }
        self.request_mode();
    }
}

fn elicitation_scope(request: &acp::CreateElicitationRequest) -> Option<&acp::ElicitationScope> {
    match &request.mode {
        acp::ElicitationMode::Form(form) => Some(&form.scope),
        acp::ElicitationMode::Url(url) => Some(&url.scope),
        _ => None,
    }
}
