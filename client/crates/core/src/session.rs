use std::collections::{BTreeMap, BTreeSet, HashMap};

use acp_client::{
    AcpError, AgentEvent, LoadId, MaybeUndefined, PendingRequestId, PromptId, schema as acp,
};

use crate::content::{block_text, can_show, elicitation_session, error_text, exit_text};
use crate::tools::{self, ToolSlot};
use crate::{
    Activity, Asked, Block, BlockId, BlockKind, Effect, Interaction, Message, NoticeLevel, Phase,
    Queued, Said, Shell, ShellState, Step, ToolCall, activity,
};

/// The state of one conversation. See the crate documentation for the order
/// in which the UI must call it.
#[derive(Debug, PartialEq)]
pub struct Session {
    session_id: acp::SessionId,
    blocks: Vec<Block>,
    phase: Phase,
    /// A Host prompt may belong to a different terminal. Such a turn has
    /// no local PromptId and ends with an ordered status notification.
    host: Option<acp_client::HostStatus>,
    interactions: Vec<Interaction>,
    queue: Vec<Queued>,
    /// The block of the user's command that runs now.
    shell: Option<usize>,
    /// What commands printed since the last message, for the next one.
    reports: Vec<String>,

    /// The text of the message sent last and the reports sent with it, in
    /// case it comes back unsent.
    sent: (String, Vec<String>),
    /// The running prompt, once the UI reported its id.
    prompt: Option<PromptId>,
    /// The running history load.
    loading: Option<LoadId>,
    /// Text stream in the last block; `None` if the last block is no text.
    stream: Option<Stream>,
    /// The message sent in this turn, which the agent may send back.
    echo: Option<Echo>,
    /// First block of the current turn.
    turn_start: usize,
    /// The current turn's plan.
    plan: Option<usize>,
    tools: HashMap<acp::ToolCallId, ToolSlot>,
    /// Calls that set the checklist and have no row of their own.
    held: HashMap<acp::ToolCallId, (ToolCall, ToolSlot)>,
    /// The time the UI told last; `None` until it does.
    now: Option<u64>,
    /// Compactions shown, by id: block index and whether it still runs.
    compactions: BTreeMap<String, (usize, bool)>,
    /// Requests that were answered or withdrawn. A withdrawal can overtake
    /// its request, so ids are kept even if the request was never seen.
    settled: BTreeSet<PendingRequestId>,
    /// Links the user agreed to open whose completion is not reported yet.
    opened_links: BTreeSet<String>,

    title: Option<String>,
    updated_at: Option<String>,
    usage: Option<acp::UsageUpdate>,
    modes: Vec<acp::SessionMode>,
    current_mode: Option<acp::SessionModeId>,
    config_options: Vec<acp::SessionConfigOption>,
    commands: Vec<acp::AvailableCommand>,
}

#[derive(Debug, Clone, Copy, PartialEq)]
enum Voice {
    User,
    Agent,
    Thought,
}

#[derive(Debug, PartialEq)]
struct Stream {
    voice: Voice,
    message_id: Option<acp::MessageId>,
    open: bool,
}

#[derive(Debug, PartialEq)]
struct Echo {
    text: String,
    /// How many bytes of `text` the agent has sent back.
    seen: usize,
}

/// Why a turn ended early.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Cause {
    User,
    Fault,
}

impl Session {
    pub fn new(session_id: acp::SessionId) -> Self {
        Self {
            session_id,
            blocks: Vec::new(),
            phase: Phase::Idle,
            host: None,
            interactions: Vec::new(),
            queue: Vec::new(),
            shell: None,
            reports: Vec::new(),
            sent: Default::default(),
            prompt: None,
            loading: None,
            stream: None,
            echo: None,
            turn_start: 0,
            plan: None,
            tools: HashMap::new(),
            held: HashMap::new(),
            now: None,
            compactions: BTreeMap::new(),
            settled: BTreeSet::new(),
            opened_links: BTreeSet::new(),
            title: None,
            updated_at: None,
            usage: None,
            modes: Vec::new(),
            current_mode: None,
            config_options: Vec::new(),
            commands: Vec::new(),
        }
    }

    /// Tells the current time as milliseconds since any fixed moment, before
    /// what happened at that time is reported.
    pub fn set_time(&mut self, now: u64) {
        self.now = Some(now);
    }

    pub fn session_id(&self) -> &acp::SessionId {
        &self.session_id
    }

    pub fn blocks(&self) -> &[Block] {
        &self.blocks
    }

    pub fn host_status(&self) -> Option<&acp_client::HostStatus> {
        self.host.as_ref()
    }

    pub fn phase(&self) -> Phase {
        self.phase
    }

    /// The question to show now; the next one follows once it is answered.
    pub fn interaction(&self) -> Option<&Interaction> {
        self.interactions.first()
    }

    /// Every open question, oldest first.
    pub fn interactions(&self) -> &[Interaction] {
        &self.interactions
    }

    /// Messages waiting for the running turn (or history load) to end. After
    /// the agent exited they stay here so that the text is not lost.
    pub fn queue(&self) -> &[Queued] {
        &self.queue
    }

    /// Queued messages wait for the user, because the last turn did not end
    /// normally. [`Session::resume_queue`] continues.
    pub fn queue_paused(&self) -> bool {
        self.ready() && !self.queue.is_empty()
    }

    /// Whether `session/load` still replays the history. Messages submitted
    /// meanwhile are queued.
    pub fn loading(&self) -> bool {
        self.loading.is_some()
    }

    pub fn title(&self) -> Option<&str> {
        self.title.as_deref()
    }

    /// ISO 8601 time of the last activity, as the agent reported it.
    pub fn updated_at(&self) -> Option<&str> {
        self.updated_at.as_deref()
    }

    /// Context use and cost; `None` until the agent reports them.
    pub fn usage(&self) -> Option<&acp::UsageUpdate> {
        self.usage.as_ref()
    }

    pub fn modes(&self) -> &[acp::SessionMode] {
        &self.modes
    }

    pub fn current_mode(&self) -> Option<&acp::SessionModeId> {
        self.current_mode.as_ref()
    }

    pub fn config_options(&self) -> &[acp::SessionConfigOption] {
        &self.config_options
    }

    pub fn commands(&self) -> &[acp::AvailableCommand] {
        &self.commands
    }

    /// Takes over the title from the agent's list of sessions.
    pub fn set_title(&mut self, title: Option<String>) {
        self.title = title;
    }

    /// Takes over the modes from a `session/new` or `session/resume` response.
    pub fn set_modes(&mut self, modes: acp::SessionModeState) {
        self.modes = modes.available_modes;
        self.current_mode = Some(modes.current_mode_id);
    }

    /// Records a successful `session/set_mode`.
    pub fn set_current_mode(&mut self, mode: acp::SessionModeId) {
        self.current_mode = Some(mode);
    }

    /// Takes over the options from a `session/new`, `session/resume` or
    /// `session/set_config_option` response.
    pub fn set_config_options(&mut self, options: Vec<acp::SessionConfigOption>) {
        self.config_options = options;
    }

    /// Shows a message of the client itself.
    pub fn notice(&mut self, level: NoticeLevel, text: impl Into<String>) {
        self.push(BlockKind::Notice {
            level,
            text: text.into(),
        });
    }

    /// Takes all queued messages back for editing. Commands stay queued
    /// unless there is nothing else; then the newest one comes back.
    pub fn take_back(&mut self) -> Vec<Queued> {
        let (messages, commands): (Vec<_>, Vec<_>) = std::mem::take(&mut self.queue)
            .into_iter()
            .partition(|entry| matches!(entry, Queued::Message(_)));
        self.queue = commands;
        if messages.is_empty() {
            self.queue.pop().into_iter().collect()
        } else {
            messages
        }
    }

    /// Whether a message would be sent rather than queued.
    fn ready(&self) -> bool {
        self.phase == Phase::Idle && self.loading.is_none() && self.shell.is_none()
    }

    /// Sends the oldest entry of a paused queue; the others follow as turns
    /// end.
    #[must_use]
    pub fn resume_queue(&mut self) -> Vec<Effect> {
        if self.queue_paused() {
            let next = self.queue.remove(0);
            self.start(next)
        } else {
            Vec::new()
        }
    }

    /// Sends a message, or queues it while something else runs. With a
    /// paused queue, it goes first and the queue follows after it.
    ///
    /// An empty message sends what commands have printed, if anything.
    #[must_use]
    pub fn submit(&mut self, message: Message) -> Vec<Effect> {
        if message.text.trim().is_empty() && (self.reports.is_empty() || !self.ready()) {
            return Vec::new();
        }
        self.start_or_queue(Queued::Message(message))
    }

    /// Runs a command of the user, or queues it like a message.
    #[must_use]
    pub fn submit_shell(&mut self, command: String) -> Vec<Effect> {
        if command.trim().is_empty() {
            return Vec::new();
        }
        self.start_or_queue(Queued::Shell(command))
    }

    fn start_or_queue(&mut self, entry: Queued) -> Vec<Effect> {
        if self.ready() {
            self.start(entry)
        } else {
            self.queue.push(entry);
            Vec::new()
        }
    }

    fn start(&mut self, entry: Queued) -> Vec<Effect> {
        match entry {
            Queued::Message(message) => self.send(message),
            Queued::Shell(command) => {
                self.shell = Some(self.push(BlockKind::Shell(Box::new(Shell {
                    command: command.clone(),
                    output: String::new(),
                    cut: false,
                    state: ShellState::Running,
                }))));
                vec![Effect::Shell(command)]
            }
        }
    }

    pub fn shell_running(&self) -> bool {
        self.shell.is_some()
    }

    /// The user's command that runs now.
    pub fn shell(&self) -> Option<&Shell> {
        match &self.blocks.get(self.shell?)?.kind {
            BlockKind::Shell(shell) => Some(shell),
            _ => None,
        }
    }

    pub fn shell_output(&mut self, text: &str) {
        if let Some(shell) = self.shell_mut() {
            shell.push(text);
        }
    }

    /// Ends the user's command. `report` tells the agent about it with the
    /// next message.
    #[must_use]
    pub fn shell_finished(&mut self, state: ShellState, report: String) -> Vec<Effect> {
        let Some(shell) = self.shell_mut() else {
            return Vec::new();
        };
        shell.state = state;
        self.shell = None;
        self.reports.push(report);
        self.resume_queue()
    }

    /// Whether the output of commands waits for the next message.
    pub fn has_reports(&self) -> bool {
        !self.reports.is_empty()
    }

    fn shell_mut(&mut self) -> Option<&mut Shell> {
        let block = self.blocks.get_mut(self.shell?)?;
        block.rev += 1;
        match &mut block.kind {
            BlockKind::Shell(shell) => Some(shell),
            _ => None,
        }
    }

    pub fn prompt_sent(&mut self, id: PromptId) {
        if self.awaits_prompt_id() {
            self.prompt = Some(id);
        }
    }

    pub fn prompt_failed(&mut self, message: &str) {
        if self.awaits_prompt_id() {
            self.end_turn(Some(Cause::Fault));
            self.notice(
                NoticeLevel::Error,
                format!("The message could not be sent: {message}"),
            );
        }
    }

    /// Reports the `session/load` call whose replay follows.
    pub fn load_started(&mut self, id: LoadId) {
        if self.phase == Phase::Idle {
            self.loading = Some(id);
        }
    }

    /// Cancels the running turn; a second call changes nothing.
    ///
    /// Its open questions disappear: the connection answers them as cancelled.
    #[must_use]
    pub fn cancel(&mut self) -> Vec<Effect> {
        if self.phase != Phase::Running {
            return Vec::new();
        }
        self.phase = Phase::Cancelling;
        let settled = &mut self.settled;
        self.interactions.retain(|interaction| {
            // Questions about another request outlive the turn.
            let keep = matches!(interaction, Interaction::Elicitation { request, .. }
                if elicitation_session(request).is_none());
            if !keep {
                settled.insert(interaction_id(interaction));
            }
            keep
        });
        vec![Effect::Cancel]
    }

    /// Answers the permission request `id`; `None` cancels it. An option the
    /// agent did not offer, or a request already gone, sends nothing.
    #[must_use]
    pub fn answer_permission(
        &mut self,
        id: PendingRequestId,
        option: Option<&acp::PermissionOptionId>,
    ) -> Vec<Effect> {
        let Some(index) = self.interactions.iter().position(|interaction| {
            matches!(interaction, Interaction::Permission { id: open, request }
            if *open == id && option.is_none_or(|option| {
                request.options.iter().any(|offered| offered.option_id == *option)
            }))
        }) else {
            return Vec::new();
        };
        if let Interaction::Permission { request, .. } = self.interactions.remove(index)
            && let Some(slot) = self.tools.get(&request.tool_call.tool_call_id).cloned()
        {
            let now = self.now;
            let rejected = option.is_some_and(|option| {
                request.options.iter().any(|offered| {
                    offered.option_id == *option
                        && matches!(
                            offered.kind,
                            acp::PermissionOptionKind::RejectOnce
                                | acp::PermissionOptionKind::RejectAlways
                        )
                })
            });
            // Thinking about the answer is not the call's own time.
            self.change_tool(&slot, |tool| {
                if tool.time.started.is_some() && !tool.finished() {
                    tool.time.started = now;
                }
                std::mem::replace(&mut tool.rejected, rejected) != rejected
            });
        }
        self.settled.insert(id);
        let outcome = match option {
            Some(option) => acp::RequestPermissionOutcome::Selected(
                acp::SelectedPermissionOutcome::new(option.clone()),
            ),
            None => acp::RequestPermissionOutcome::Cancelled,
        };
        vec![Effect::AnswerPermission { id, outcome }]
    }

    /// Answers the question `id`; one already gone sends nothing.
    #[must_use]
    pub fn answer_elicitation(
        &mut self,
        id: PendingRequestId,
        response: acp::CreateElicitationResponse,
    ) -> Vec<Effect> {
        let Some(index) = self.interactions.iter().position(
            |interaction| matches!(interaction, Interaction::Elicitation { id: open, .. } if *open == id),
        ) else {
            return Vec::new();
        };
        let interaction = self.interactions.remove(index);
        self.settled.insert(id);
        if let Interaction::Elicitation { request, .. } = interaction {
            match &request.mode {
                acp::ElicitationMode::Url(url)
                    if matches!(response.action, acp::ElicitationAction::Accept(_)) =>
                {
                    self.opened_links.insert(url.elicitation_id.0.to_string());
                }
                acp::ElicitationMode::Form(form) => {
                    let asked =
                        Asked::new(&request.message, &form.requested_schema, &response.action);
                    self.asked(&form.scope, asked);
                }
                _ => {}
            }
        }
        vec![Effect::AnswerElicitation { id, response }]
    }

    /// Applies one agent event. Events of other sessions change nothing.
    #[must_use]
    pub fn apply(&mut self, event: AgentEvent) -> Vec<Effect> {
        if self.phase == Phase::Exited {
            return Vec::new();
        }
        match event {
            AgentEvent::HostStatus(status) => {
                if status.session_id != self.session_id {
                    return Vec::new();
                }
                let running = status.running();
                let ended = status.last_outcome.as_deref() == Some("end_turn");
                let cause = match status.last_outcome.as_deref() {
                    Some("end_turn") => None,
                    Some("cancelled") => Some(Cause::User),
                    _ => Some(Cause::Fault),
                };
                let previous = self.host.replace(status);
                // Our own requests always get PromptFinished. In particular
                // an idle snapshot must not end a freshly submitted prompt.
                if self.prompt.is_none() {
                    if running && self.phase == Phase::Idle {
                        self.phase = Phase::Running;
                    } else if !running
                        && previous.is_some_and(|s| s.running())
                        && self.turn_active()
                    {
                        self.end_turn(cause);
                        if ended {
                            return self.resume_queue();
                        }
                    }
                }
                Vec::new()
            }
            AgentEvent::SessionUpdate(notification) => {
                if notification.session_id == self.session_id {
                    self.update(notification.update);
                }
                Vec::new()
            }
            AgentEvent::PermissionRequested { id, request } => self.permission(id, request),
            AgentEvent::ElicitationRequested { id, request } => self.elicitation(id, request),
            AgentEvent::ElicitationCompleted(done) => {
                if self.opened_links.remove(done.elicitation_id.0.as_ref()) {
                    self.notice(NoticeLevel::Info, "The step in the browser is complete.");
                }
                Vec::new()
            }
            AgentEvent::PendingRequestResolved { id } => {
                self.settled.insert(id);
                self.interactions
                    .retain(|interaction| interaction_id(interaction) != id);
                Vec::new()
            }
            AgentEvent::PromptFinished {
                session_id,
                prompt_id,
                result,
            } => {
                if session_id == self.session_id && self.prompt == Some(prompt_id) {
                    self.prompt_finished(result.map(|response| response.stop_reason))
                } else {
                    Vec::new()
                }
            }
            AgentEvent::LoadFinished {
                session_id,
                load_id,
                result,
            } => {
                if session_id == self.session_id && self.loading == Some(load_id) {
                    self.load_finished(result)
                } else {
                    Vec::new()
                }
            }
            AgentEvent::Exited { reason, stderr } => {
                self.end_turn(Some(Cause::Fault));
                self.phase = Phase::Exited;
                self.loading = None;
                self.interactions.clear();
                self.notice(NoticeLevel::Error, exit_text(&reason, &stderr));
                Vec::new()
            }
        }
    }

    fn send(&mut self, mut message: Message) -> Vec<Effect> {
        self.turn_start = if message.text.trim().is_empty() {
            message.content.clear();
            self.blocks.len()
        } else {
            self.push(BlockKind::User(message.text.clone()))
        };
        self.sent = (message.text.clone(), Vec::new());
        // A command must stay at the very start to be one.
        if !message.text.starts_with('/') {
            let reports = std::mem::take(&mut self.reports);
            self.sent.1.clone_from(&reports);
            message
                .content
                .splice(0..0, reports.into_iter().map(Into::into));
        }
        self.plan = None;
        self.phase = Phase::Running;
        self.prompt = None;
        let text = message.content.iter().filter_map(|block| match block {
            acp::ContentBlock::Text(text) => Some(text.text.as_str()),
            _ => None,
        });
        self.echo = Some(Echo {
            text: text.collect(),
            seen: 0,
        });
        vec![Effect::Prompt(message)]
    }

    fn turn_active(&self) -> bool {
        matches!(self.phase, Phase::Running | Phase::Cancelling)
    }

    fn awaits_prompt_id(&self) -> bool {
        self.turn_active() && self.prompt.is_none() && self.echo.is_some()
    }

    fn prompt_finished(&mut self, result: Result<acp::StopReason, AcpError>) -> Vec<Effect> {
        let cancelling = self.phase == Phase::Cancelling;
        let notice = match &result {
            Ok(acp::StopReason::EndTurn) => None,
            Ok(acp::StopReason::Cancelled) => Some((NoticeLevel::Info, INTERRUPTED.into())),
            Ok(acp::StopReason::MaxTokens) => Some((
                NoticeLevel::Warning,
                "The agent stopped: the token limit was reached.".into(),
            )),
            Ok(acp::StopReason::MaxTurnRequests) => Some((
                NoticeLevel::Warning,
                "The agent stopped: the limit of requests per turn was reached.".into(),
            )),
            Ok(acp::StopReason::Refusal) => Some((
                NoticeLevel::Warning,
                "The agent refused to continue.".into(),
            )),
            Ok(_) => Some((
                NoticeLevel::Warning,
                "The agent stopped for an unknown reason.".into(),
            )),
            Err(err) if cancelling && err.code == AcpError::REQUEST_CANCELLED => {
                Some((NoticeLevel::Info, INTERRUPTED.into()))
            }
            Err(err) => Some((NoticeLevel::Error, error_text(err))),
        };
        self.end_turn(match &result {
            _ if cancelling => Some(Cause::User),
            Ok(acp::StopReason::Cancelled) => Some(Cause::User),
            Ok(_) => None,
            Err(_) => Some(Cause::Fault),
        });
        if let Some((level, text)) = notice {
            self.notice(level, text);
        }
        // Withdrawn while the agent was away, or refused by the Host.
        let unsent = match &result {
            Ok(acp::StopReason::Cancelled) => self.host.as_ref().is_some_and(|s| s.lost()),
            Err(err) => err.is_unsent(),
            Ok(_) => false,
        };
        if unsent {
            let (text, mut reports) = std::mem::take(&mut self.sent);
            reports.append(&mut self.reports);
            self.reports = reports;
            return vec![Effect::Return(text)];
        }
        // After an error the user may want to say something else.
        let go_on = match &result {
            Ok(acp::StopReason::EndTurn | acp::StopReason::Cancelled) => true,
            Err(err) => cancelling && err.code == AcpError::REQUEST_CANCELLED,
            Ok(_) => false,
        };
        if go_on {
            self.resume_queue()
        } else {
            Vec::new()
        }
    }

    /// Back to idle. A turn that was cut short also ends what it left running.
    fn end_turn(&mut self, cut: Option<Cause>) {
        self.close_stream();
        if let Some(cause) = cut {
            self.end_calls(cause);
            for (index, running) in self.compactions.values_mut() {
                if std::mem::take(running) {
                    set_notice(
                        &mut self.blocks[*index],
                        NoticeLevel::Info,
                        COMPACTION_CANCELLED.into(),
                    );
                }
            }
        }
        self.phase = Phase::Idle;
        self.prompt = None;
        self.echo = None;
    }

    /// Nobody works on the checklist of a turn that was cut short.
    fn stop_plan(&mut self) {
        let Some(block) = self.plan.and_then(|index| self.blocks.get_mut(index)) else {
            return;
        };
        if let BlockKind::Plan(steps) = &mut block.kind {
            let at = steps
                .iter()
                .position(|step| step.state == crate::StepState::Active)
                .or_else(|| steps.iter().position(|step| !step.over()));
            if let Some(at) = at {
                steps[at].state = crate::StepState::Stopped;
                block.rev += 1;
            }
        }
    }

    /// Ends the calls that the turn left running.
    fn end_calls(&mut self, cause: Cause) {
        self.stop_plan();
        for block in &mut self.blocks[self.turn_start..] {
            if let BlockKind::Tool(tool) = &mut block.kind {
                let mut end = |tool: &mut ToolCall| {
                    if !tool.finished() {
                        tool.status = acp::ToolCallStatus::Failed;
                        tool.stopped = cause == Cause::User;
                        tool.time.pass(true, self.now);
                        block.rev += 1;
                    }
                };
                end(tool);
                tool.children.iter_mut().for_each(end);
            }
        }
    }

    /// The replayed history says that the user interrupted this turn.
    fn replayed_interruption(&mut self) {
        self.close_stream();
        self.end_calls(Cause::User);
        self.notice(NoticeLevel::Info, INTERRUPTED);
    }

    fn load_finished(&mut self, result: Result<acp::LoadSessionResponse, AcpError>) -> Vec<Effect> {
        self.loading = None;
        if !self.turn_active() {
            self.close_stream();
        }
        match result {
            Ok(response) => {
                if response
                    .meta
                    .as_ref()
                    .and_then(|meta| meta.get("com.subagent/historyTruncated"))
                    .and_then(serde_json::Value::as_bool)
                    == Some(true)
                {
                    self.notice(
                        NoticeLevel::Warning,
                        "Earlier messages are unavailable in this replay.",
                    );
                }
                if let Some(modes) = response.modes {
                    self.set_modes(modes);
                }
                if let Some(options) = response.config_options {
                    self.set_config_options(options);
                }
                self.resume_queue()
            }
            Err(err) => {
                self.notice(
                    NoticeLevel::Error,
                    format!("The history could not be loaded: {}", error_text(&err)),
                );
                Vec::new()
            }
        }
    }

    fn update(&mut self, update: acp::SessionUpdate) {
        match update {
            acp::SessionUpdate::UserMessageChunk(chunk) => self.user_chunk(chunk),
            // What a subagent says belongs to the call that started it.
            acp::SessionUpdate::AgentMessageChunk(chunk) => {
                match self.subagent(chunk.meta.as_ref()) {
                    Some(index) => self.said(index, chunk),
                    None => {
                        self.append(Voice::Agent, chunk.message_id, block_text(chunk.content));
                    }
                }
            }
            acp::SessionUpdate::AgentThoughtChunk(chunk) => {
                if self.subagent(chunk.meta.as_ref()).is_none() {
                    self.append(Voice::Thought, chunk.message_id, block_text(chunk.content));
                }
            }
            acp::SessionUpdate::ToolCall(call) => self.tool_call(call),
            acp::SessionUpdate::ToolCallUpdate(update) => self.tool_update(update),
            acp::SessionUpdate::Plan(plan) => {
                self.plan(plan.entries.into_iter().map(Step::from).collect());
            }
            acp::SessionUpdate::Notice(notice) => {
                let level = match notice.severity {
                    acp::NoticeSeverity::Warning => NoticeLevel::Warning,
                    acp::NoticeSeverity::Error => NoticeLevel::Error,
                    _ => NoticeLevel::Info,
                };
                let text = match notice.description {
                    Some(description) => format!("{}\n{description}", notice.title),
                    None => notice.title,
                };
                self.notice(level, text);
            }
            acp::SessionUpdate::CompactionUpdate(update) => self.compaction(update),
            // The rest is state around the conversation. It may arrive in the
            // middle of a message, which must not be split by it.
            acp::SessionUpdate::AvailableCommandsUpdate(update) => {
                self.commands = update.available_commands;
            }
            acp::SessionUpdate::CurrentModeUpdate(update) => {
                self.current_mode = Some(update.current_mode_id);
            }
            acp::SessionUpdate::ConfigOptionUpdate(update) => {
                self.config_options = update.config_options;
            }
            acp::SessionUpdate::SessionInfoUpdate(update) => {
                patch(&mut self.title, update.title);
                patch(&mut self.updated_at, update.updated_at);
                let turn = update.meta.as_ref();
                let turn = turn.and_then(|meta| meta.get("com.subagent/turn"));
                let reason = turn.and_then(|turn| turn.get("stopReason")?.as_str());
                if self.loading.is_some() && reason == Some("cancelled") {
                    self.replayed_interruption();
                }
            }
            acp::SessionUpdate::UsageUpdate(mut update) => {
                // Not mentioning the cost does not make it unknown again.
                if update.cost.is_none() {
                    update.cost = self.usage.take().and_then(|usage| usage.cost);
                }
                self.usage = Some(update);
            }
            // CompactionSummaryChunk: the summary is the agent's working
            // context, not part of the conversation. Others: unknown kinds.
            _ => {}
        }
    }

    /// The block of the subagent that a chunk of text belongs to.
    fn subagent(&self, meta: Option<&acp::Meta>) -> Option<usize> {
        self.subagent_block(tools::About::read(meta).parent.as_ref())
    }

    fn said(&mut self, index: usize, chunk: acp::ContentChunk) {
        let text = block_text(chunk.content);
        let block = &mut self.blocks[index];
        let BlockKind::Tool(tool) = &mut block.kind else {
            return;
        };
        if text.is_empty() {
            return;
        }
        let after = tool.children.len();
        match tool.said.last_mut() {
            Some(last) if last.after == after && last.message == chunk.message_id => {
                last.text.push_str(&text);
            }
            _ if text.trim().is_empty() => return,
            _ => tool.said.push(Said {
                after,
                text,
                message: chunk.message_id,
            }),
        }
        block.rev += 1;
    }

    /// Shows a user message, unless it is this turn's own one coming back.
    fn user_chunk(&mut self, chunk: acp::ContentChunk) {
        // Of an own message, only the text is compared.
        if self.echo.is_some() && !matches!(chunk.content, acp::ContentBlock::Text(_)) {
            return;
        }
        let mut text = block_text(chunk.content);
        if self.loading.is_some() && CLAUDE_INTERRUPTED.contains(&text.trim()) {
            return self.replayed_interruption();
        }
        if let Some(echo) = &mut self.echo {
            let rest = &echo.text[echo.seen..];
            if rest.starts_with(&text) {
                echo.seen += text.len();
                // Starting over also covers an echo that is sent twice.
                if echo.seen == echo.text.len() {
                    echo.seen = 0;
                }
                return;
            }
            if text.trim() == rest.trim() {
                echo.seen = 0;
                return;
            }
            // A different message after all: show the part held back too.
            text.insert_str(0, &echo.text[..echo.seen]);
            echo.seen = 0;
        }
        self.append(Voice::User, chunk.message_id, text);
    }

    /// Appends to the open text block, or opens a new one.
    fn append(&mut self, voice: Voice, message_id: Option<acp::MessageId>, text: String) {
        if text.is_empty() {
            return;
        }
        if let Some(stream) = &mut self.stream
            && stream.voice == voice
            && let Some(block) = self.blocks.last_mut()
        {
            let continues = match (&stream.message_id, &message_id) {
                // Also after an earlier block changed in between.
                (Some(current), Some(new)) => current == new,
                _ => stream.open,
            };
            if continues {
                match &mut block.kind {
                    BlockKind::User(old) => old.push_str(&text),
                    BlockKind::Agent { text: old, open }
                    | BlockKind::Thought { text: old, open } => {
                        old.push_str(&text);
                        *open = true;
                    }
                    BlockKind::Tool(_)
                    | BlockKind::Shell(_)
                    | BlockKind::Plan(_)
                    | BlockKind::Asked(_)
                    | BlockKind::Notice { .. } => {}
                }
                block.rev += 1;
                stream.open = true;
                if stream.message_id.is_none() {
                    stream.message_id = message_id;
                }
                return;
            }
        }
        // Codex sends messages of one space, which would part the calls
        // around them.
        if voice != Voice::User && text.trim().is_empty() {
            return;
        }
        let index = self.push(match voice {
            Voice::User => BlockKind::User(text),
            Voice::Agent => BlockKind::Agent { text, open: true },
            Voice::Thought => BlockKind::Thought { text, open: true },
        });
        // In a replayed history, user messages are what separates the turns.
        if voice == Voice::User && !self.turn_active() {
            self.turn_start = index;
            self.plan = None;
        }
        self.stream = Some(Stream {
            voice,
            message_id,
            open: true,
        });
    }

    fn close_stream(&mut self) {
        let Some(stream) = &mut self.stream else {
            return;
        };
        if std::mem::take(&mut stream.open)
            && let Some(block) = self.blocks.last_mut()
            && let BlockKind::Agent { open, .. } | BlockKind::Thought { open, .. } = &mut block.kind
        {
            *open = false;
            block.rev += 1;
        }
    }

    /// Adds a block, which ends the text before it. Returns its index.
    fn push(&mut self, kind: BlockKind) -> usize {
        self.close_stream();
        self.stream = None;
        let index = self.blocks.len();
        self.blocks.push(Block {
            id: BlockId(index as u64),
            rev: 0,
            kind,
        });
        index
    }

    fn tool_call(&mut self, call: acp::ToolCall) {
        self.close_stream();
        let id = call.tool_call_id.clone();
        let about = tools::About::read(call.meta.as_ref());
        if !self.tools.contains_key(&id) && !self.held.contains_key(&id) {
            let mut new = ToolCall::new(id.0.to_string());
            new.title.clone_from(&call.title);
            new.name.clone_from(&about.name);
            if about.parent.is_none() && activity::sets_steps(&new) {
                self.held.insert(id.clone(), (new, ToolSlot::default()));
            }
        }
        if let Some((mut held, mut slot)) = self.held.remove(&id) {
            let told = about.add_to(&mut held);
            let changed = tools::merge_call(&mut held, &mut slot, call) || told;
            return self.hold(id, held, slot, changed);
        }
        let mut slot = match self.tools.remove(&id) {
            Some(slot) if !self.is_reused(&slot) => slot,
            _ => self.new_tool(&id, about.parent.as_ref()),
        };
        self.change_tool(&slot.clone(), |tool| {
            let claude = about.claude;
            let told = about.add_to(tool);
            let changed = tools::merge_call(tool, &mut slot, call) || told;
            (claude && tools::note_refusal(tool)) || changed
        });
        self.tools.insert(id, slot);
    }

    fn tool_update(&mut self, update: acp::ToolCallUpdate) {
        self.close_stream();
        let id = update.tool_call_id;
        let about = tools::About::read(update.meta.as_ref());
        if let Some((mut held, mut slot)) = self.held.remove(&id) {
            let told = about.add_to(&mut held);
            let changed = tools::merge_update(&mut held, &mut slot.titled, update.fields) || told;
            return self.hold(id, held, slot, changed);
        }
        let mut slot = match self.tools.remove(&id) {
            Some(slot) => slot,
            None => self.new_tool(&id, about.parent.as_ref()),
        };
        self.change_tool(&slot.clone(), |tool| {
            let claude = about.claude;
            let told = about.add_to(tool);
            let changed = tools::merge_update(tool, &mut slot.titled, update.fields) || told;
            (claude && tools::note_refusal(tool)) || changed
        });
        self.tools.insert(id, slot);
    }

    /// A call that sets the checklist shows as the checklist, once it went
    /// well. One that failed or is not understood becomes a row like others.
    fn hold(&mut self, id: acp::ToolCallId, mut call: ToolCall, slot: ToolSlot, changed: bool) {
        if self.loading.is_none() {
            call.time.pass(call.finished(), self.now);
        }
        if call.finished() {
            let done = call.status == acp::ToolCallStatus::Completed;
            match activity::steps(&call).filter(|_| done) {
                Some(steps) if changed => self.plan(steps),
                Some(_) => {}
                None => return self.show(id, call, slot),
            }
        }
        // Kept when it is over too: an update may still follow.
        self.held.insert(id, (call, slot));
    }

    fn show(&mut self, id: acp::ToolCallId, call: ToolCall, mut slot: ToolSlot) {
        slot.index = self.push(BlockKind::Tool(Box::new(call)));
        self.tools.insert(id, slot);
    }

    /// The checklist of the current turn.
    pub fn steps(&self) -> Option<&[Step]> {
        match &self.blocks.get(self.plan?)?.kind {
            BlockKind::Plan(steps) => Some(steps),
            _ => None,
        }
    }

    /// Some agents count tool calls from one in every turn. A finished call
    /// of an earlier turn is history that a new call must not overwrite.
    fn is_reused(&self, slot: &ToolSlot) -> bool {
        slot.index < self.turn_start
            && matches!(&self.blocks[slot.index].kind,
                BlockKind::Tool(tool) if tools::is_finished(tool.status))
    }

    /// A new block, or a new call inside the shown call of the subagent
    /// that made it.
    fn new_tool(&mut self, id: &acp::ToolCallId, parent: Option<&acp::ToolCallId>) -> ToolSlot {
        if let Some(index) = self.subagent_block(parent)
            && let BlockKind::Tool(tool) = &mut self.blocks[index].kind
        {
            tool.children.push(ToolCall::new(id.0.to_string()));
            return ToolSlot {
                index,
                announced: false,
                titled: false,
                child: Some(tool.children.len() - 1),
            };
        }
        ToolSlot {
            index: self.push(BlockKind::Tool(Box::new(ToolCall::new(id.0.to_string())))),
            announced: false,
            titled: false,
            child: None,
        }
    }

    /// The block of a shown call that is no subagent's call itself:
    /// subagents do not nest further on screen.
    fn subagent_block(&self, parent: Option<&acp::ToolCallId>) -> Option<usize> {
        let slot = self.tools.get(parent?)?;
        slot.child.is_none().then_some(slot.index)
    }

    fn change_tool(&mut self, slot: &ToolSlot, change: impl FnOnce(&mut ToolCall) -> bool) {
        let block = &mut self.blocks[slot.index];
        let BlockKind::Tool(tool) = &mut block.kind else {
            return;
        };
        let tool = match slot.child {
            Some(child) => match tool.children.get_mut(child) {
                Some(child) => child,
                None => return,
            },
            None => tool,
        };
        let (known, over) = (tool.time, tool.finished());
        let mut changed = change(tool);
        // Agents report what they stopped for the user as failed.
        if self.phase == Phase::Cancelling && !over && tool.finished() {
            tool.stopped = true;
        }
        // A replay arrives at once, whatever the calls once took.
        if self.loading.is_none() {
            tool.time.pass(tool.finished(), self.now);
            changed |= tool.time != known;
        }
        if changed {
            block.rev += 1;
        }
    }

    /// Keeps an answer in the conversation: in the call that asked, if shown.
    fn asked(&mut self, scope: &acp::ElicitationScope, asked: Asked) {
        let acp::ElicitationScope::Session(scope) = scope else {
            return;
        };
        let slot = match &scope.tool_call_id {
            Some(id) => self.tools.get(id),
            None => self.open_question(),
        };
        match slot.cloned() {
            Some(slot) => self.change_tool(&slot, |tool| {
                tool.asked = Some(asked);
                true
            }),
            None => {
                self.push(BlockKind::Asked(asked));
            }
        }
    }

    /// The call that waits for an answer, for agents that do not say which.
    fn open_question(&self) -> Option<&ToolSlot> {
        let mut slots: Vec<_> = self.tools.values().collect();
        slots.retain(|slot| slot.child.is_none() && slot.index >= self.turn_start);
        slots.sort_by_key(|slot| slot.index);
        slots.into_iter().rev().find(|slot| {
            matches!(&self.blocks[slot.index].kind, BlockKind::Tool(call)
                if !call.finished() && call.asked.is_none()
                    && matches!(call.activity(), Activity::Ask(_)))
        })
    }

    fn plan(&mut self, entries: Vec<Step>) {
        self.close_stream();
        match self.plan {
            Some(index) => {
                let block = &mut self.blocks[index];
                let kind = BlockKind::Plan(entries);
                if block.kind != kind {
                    block.kind = kind;
                    block.rev += 1;
                }
            }
            None if entries.is_empty() => {}
            None => self.plan = Some(self.push(BlockKind::Plan(entries))),
        }
    }

    fn compaction(&mut self, update: acp::CompactionUpdate) {
        self.close_stream();
        let running = update.status == acp::CompactionStatus::InProgress;
        let (level, text) = match update.status {
            acp::CompactionStatus::InProgress => (
                NoticeLevel::Info,
                "Compacting the conversation…".to_string(),
            ),
            acp::CompactionStatus::Completed => (
                NoticeLevel::Info,
                "The conversation was compacted.".to_string(),
            ),
            acp::CompactionStatus::Cancelled => (NoticeLevel::Info, COMPACTION_CANCELLED.into()),
            acp::CompactionStatus::Failed => (
                NoticeLevel::Warning,
                match update.error {
                    MaybeUndefined::Value(error) => format!("Compaction failed: {error}"),
                    _ => "Compaction failed.".to_string(),
                },
            ),
            // A status of a newer protocol: keep what is shown.
            _ => return,
        };
        let id = update.compaction_id.0.to_string();
        let index = match self.compactions.get(&id) {
            Some((index, _)) => {
                set_notice(&mut self.blocks[*index], level, text);
                *index
            }
            None => self.push(BlockKind::Notice { level, text }),
        };
        self.compactions.insert(id, (index, running));
    }

    fn permission(
        &mut self,
        id: PendingRequestId,
        request: acp::RequestPermissionRequest,
    ) -> Vec<Effect> {
        if request.session_id != self.session_id || !self.is_new_request(id) {
            return Vec::new();
        }
        // The request may be the first to describe the call.
        self.tool_update(request.tool_call.clone());
        let call = &request.tool_call.tool_call_id;
        if let Some((held, slot)) = self.held.remove(call) {
            self.show(call.clone(), held, slot);
        }
        if self.phase == Phase::Cancelling {
            self.settled.insert(id);
            let outcome = acp::RequestPermissionOutcome::Cancelled;
            return vec![Effect::AnswerPermission { id, outcome }];
        }
        self.interactions
            .push(Interaction::Permission { id, request });
        Vec::new()
    }

    fn elicitation(
        &mut self,
        id: PendingRequestId,
        request: acp::CreateElicitationRequest,
    ) -> Vec<Effect> {
        let session = elicitation_session(&request);
        if session.is_some_and(|session| *session != self.session_id) || !self.is_new_request(id) {
            return Vec::new();
        }
        let refusal = if !can_show(&request) {
            self.notice(
                NoticeLevel::Warning,
                format!(
                    "A question of a type this client does not know was declined: {}",
                    request.message
                ),
            );
            acp::ElicitationAction::Decline
        } else if session.is_some() && self.phase == Phase::Cancelling {
            acp::ElicitationAction::Cancel
        } else {
            self.interactions
                .push(Interaction::Elicitation { id, request });
            return Vec::new();
        };
        self.settled.insert(id);
        vec![Effect::AnswerElicitation {
            id,
            response: acp::CreateElicitationResponse::new(refusal),
        }]
    }

    fn is_new_request(&self, id: PendingRequestId) -> bool {
        !self.settled.contains(&id)
            && !self
                .interactions
                .iter()
                .any(|interaction| interaction_id(interaction) == id)
    }
}

const INTERRUPTED: &str = "Interrupted.";
/// How Claude Code writes down an interruption, as a message of the user.
const CLAUDE_INTERRUPTED: [&str; 2] = [
    "[Request interrupted by user]",
    "[Request interrupted by user for tool use]",
];
const COMPACTION_CANCELLED: &str = "Compaction was cancelled.";

fn interaction_id(interaction: &Interaction) -> PendingRequestId {
    match interaction {
        Interaction::Permission { id, .. } | Interaction::Elicitation { id, .. } => *id,
    }
}

fn set_notice(block: &mut Block, level: NoticeLevel, text: String) {
    let kind = BlockKind::Notice { level, text };
    if block.kind != kind {
        block.kind = kind;
        block.rev += 1;
    }
}

fn patch(slot: &mut Option<String>, change: MaybeUndefined<String>) {
    match change {
        MaybeUndefined::Undefined => {}
        MaybeUndefined::Null => *slot = None,
        MaybeUndefined::Value(value) => *slot = Some(value),
    }
}
