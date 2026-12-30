//! `/agent`: another agent takes over, with this conversation if the user
//! wants. The agents are config.toml's local ones and those the server
//! offers the API key; a bare `sub-next` starts with this list.

use std::sync::Arc;
use std::time::{Duration, Instant};

use acp_client::AgentCommand;
use serde_json::json;
use sub_core::{NoticeLevel, Phase};
use sub_wire::proto::MeResponse;

use super::{App, HINT_TIME, Stage, Task};
use crate::choices::one_line;
use crate::page::{Action, Page};
use crate::picker::{Item, Picker};
use crate::reader::Reader;
use crate::{server, theme};

/// How long the list waits for the server.
const SERVER_WAIT: Duration = Duration::from_secs(5);
/// No configured agent has such an id: those have a `local:`.
const DEMO: &str = "demo:";
const LOOKING: &str = "Asking the server for its agents…";

/// An agent `/agent` can switch to.
#[derive(Debug, Clone)]
pub struct AgentChoice {
    /// What `default_agent` names: `claude` on the server, `local:claude`
    /// on this machine.
    pub id: String,
    pub name: String,
    pub command: AgentCommand,
    /// Runs on the server.
    pub cloud: bool,
    /// Why it cannot start now.
    pub unavailable: Option<String>,
}

/// The command that runs a server's agent, by its name.
pub type CloudCommand = Arc<dyn Fn(&str) -> AgentCommand + Send + Sync>;

const HANDOFF: &str = "_com.subagent/session/handoff";

/// What `/agent` offers.
#[derive(Default)]
pub struct Agents {
    local: Vec<AgentChoice>,
    /// Local agents whose program was not found, with how to get it. They
    /// are listed only when nothing can start.
    missing: Vec<AgentChoice>,
    /// The scripted agent, listed with them.
    demo: Option<AgentCommand>,
    /// The settings were opened from the first list, which comes back.
    pub(super) connecting: bool,
    /// Counts the handoffs prepared, so that only the last one is shown.
    reviews: u64,
    cloud: Option<CloudCommand>,
    pub(super) relay: Option<AgentCommand>,
    /// config.toml names a server and an API key.
    server: bool,
    /// config.toml's `default_agent`.
    default: String,
    /// The server's last answer: its agents, or why there are none.
    found: Option<Result<Vec<AgentChoice>, String>>,
    asking: bool,
    /// What the open list shows; its actions are places in it.
    shown: Vec<AgentChoice>,
    /// The page of that list.
    page: Option<u64>,
    /// /handoff goes straight to the preview when an agent is selected.
    handing_off: bool,
    /// Workspace activity, read separately from the network catalog.
    active: String,
}

impl Agents {
    /// `cloud` makes the commands of the server's agents, which are asked
    /// for when `server` says config.toml names one.
    pub fn new(
        local: Vec<AgentChoice>,
        cloud: Option<CloudCommand>,
        server: bool,
        default: String,
    ) -> Self {
        Self {
            local,
            cloud,
            server,
            default,
            ..Self::default()
        }
    }

    pub fn with_missing(mut self, missing: Vec<AgentChoice>) -> Self {
        self.missing = missing;
        self
    }

    pub fn with_demo(mut self, demo: Option<AgentCommand>) -> Self {
        self.demo = demo;
        self
    }

    pub fn with_relay(mut self, relay: AgentCommand) -> Self {
        self.relay = Some(relay);
        self
    }

    /// Resolve a name only through the trusted set of command builders.
    pub(super) fn resolve(&self, id: &str) -> Option<AgentCommand> {
        if let Some(name) = id.strip_prefix("cloud:") {
            if !self.server || sub_wire::proto::valid_agent_name(name).is_err() {
                return None;
            }
            return Some((self.cloud.as_ref()?)(name));
        }
        self.local
            .iter()
            .find(|choice| choice.id == id)
            .map(|choice| choice.command.clone())
    }

    /// Discard discovery results tied to the previous sign-in. Local
    /// executable choices never depend on an API key.
    pub(super) fn refresh(&mut self) {
        self.page = None;
        self.found = None;
        self.shown.clear();
        self.asking = false;
        let config = sub_wire::config::default_client_path()
            .and_then(|path| sub_wire::config::load_client(&path));
        self.server = false;
        if let Ok(config) = config {
            self.server = !config.server.trim().is_empty() && !config.token.is_empty();
            self.default = config.default_agent;
        }
    }

    pub fn is_empty(&self) -> bool {
        self.local.is_empty() && !(self.server && self.cloud.is_some())
    }

    /// There must be another destination. Let the command open the picker
    /// while cloud discovery is still pending or can be retried.
    pub(super) fn can_offer_handoff(&self, active: &AgentCommand) -> bool {
        let usable =
            |choice: &AgentChoice| choice.command != *active && choice.unavailable.is_none();
        self.local.iter().any(usable)
            || self.server
                && self.cloud.is_some()
                && match &self.found {
                    Some(Ok(choices)) => choices.iter().any(usable),
                    _ => true,
                }
    }

    /// Every agent, those that can start first, then the default, cloud
    /// before local; and a line on what is missing.
    fn list(&self) -> (Vec<AgentChoice>, Option<String>) {
        let mut all = Vec::new();
        let note = match (&self.found, self.cloud.is_some() && self.server) {
            (_, false) => Some("Local agents only · sub login to connect".to_string()),
            (None, true) => Some(LOOKING.to_string()),
            (Some(Ok(cloud)), true) => {
                all.extend(cloud.iter().cloned());
                self.asking.then(|| LOOKING.to_string())
            }
            (Some(Err(why)), true) => Some(format!("No cloud agents: {why}")),
        };
        all.extend(self.local.iter().cloned());
        let local_default = format!("local:{}", self.default);
        all.sort_by_key(|agent| {
            let rank = if agent.id == self.default {
                0
            } else if agent.id == local_default {
                1
            } else {
                2
            };
            (agent.unavailable.is_some(), rank)
        });
        (all, note)
    }
}

/// The server's agents for the key. Names come from the server and become
/// a word of a command line: anything but a plain name is left out.
fn cloud_choices(me: &MeResponse, command: &CloudCommand) -> Vec<AgentChoice> {
    me.agents
        .iter()
        .filter(|agent| sub_wire::proto::valid_agent_name(&agent.name).is_ok())
        .map(|agent| AgentChoice {
            id: agent.name.clone(),
            name: agent.name.clone(),
            command: command(&agent.name),
            cloud: true,
            unavailable: if !agent.allowed {
                Some("not allowed for your key".to_string())
            } else if !agent
                .acp
                .unwrap_or(matches!(agent.name.as_str(), "claude" | "codex"))
            {
                Some(format!("native only · sub pty {}", agent.name))
            } else if !agent.ready {
                Some("no account ready".to_string())
            } else {
                None
            },
        })
        .collect()
}

impl App {
    /// Only a command produced from our configuration may switch to another
    /// Host agent. Untrusted ACP metadata cannot name arbitrary programs.
    pub(crate) fn target_name(&self) -> Option<&str> {
        let command = self.preparing.as_deref()?;
        self.command_label(command).map(|(name, _)| name)
    }

    /// Whether the agent being opened runs on the server.
    pub(crate) fn opens_cloud(&self) -> bool {
        let command = self.preparing.as_deref().unwrap_or(&self.command);
        self.command_label(command).is_some_and(|(_, cloud)| cloud)
    }

    pub(crate) fn agent_label(&self) -> Option<(&str, bool)> {
        self.command_label(&self.command)
    }

    /// The agent in use if we know it, by its id in our configuration or on
    /// the server, else by the program that runs it.
    pub(crate) fn known_agent(&self) -> Option<crate::logos::Known> {
        let id = self
            .agents
            .local
            .iter()
            .find(|choice| choice.command == self.command)
            .map(|choice| choice.id.strip_prefix("local:").unwrap_or(&choice.id))
            .or_else(|| self.agent_label().map(|(name, _)| name));
        id.and_then(crate::logos::of).or_else(|| {
            let program = std::path::Path::new(&self.command.command);
            crate::logos::of(program.file_stem()?.to_str()?)
        })
    }

    fn command_label<'a>(&'a self, command: &'a AgentCommand) -> Option<(&'a str, bool)> {
        if let Some(agent) = self
            .agents
            .local
            .iter()
            .find(|choice| choice.command == *command)
        {
            return Some((&agent.name, false));
        }
        let id = command.args.get(1)?;
        let name = id.strip_prefix("cloud:")?;
        (self.agents.cloud.as_ref()?(name) == *command).then_some((name, true))
    }

    pub fn choose_agent(&mut self) {
        self.agent_list(false);
    }

    pub fn choose_handoff(&mut self, now: Instant) {
        if self.can_handoff(now) {
            self.agent_list(true);
        }
    }

    fn agent_list(&mut self, handing_off: bool) {
        self.agents.handing_off = handing_off;
        self.agents.active.clear();
        let (picker, _) = self.agent_picker();
        let id = self.show_page(|id| Page::picker(id, picker));
        self.agents.page = Some(id);
        self.agents.asking = false;
        self.ask_for_agents();
        if self.stage == Stage::Picking
            && let Some(relay) = self.agents.relay.clone()
        {
            let cwd = self.cwd.clone();
            self.spawn(async move {
                let rows = super::host::workspace_list(relay, cwd)
                    .await
                    .unwrap_or_default();
                let mut active = Vec::new();
                for (state, label) in [(0, "waiting"), (1, "running")] {
                    let count = rows
                        .iter()
                        .filter(|s| crate::sessions::rank(s) == state)
                        .count();
                    if count > 0 {
                        active.push(format!("{count} {label}"));
                    }
                }
                Task::Then(Box::new(move |app, _| {
                    if !active.is_empty() && app.agents.page == Some(id) {
                        app.agents.active = active.join(" · ");
                        app.refresh_agent_picker();
                    }
                }))
            });
        }
    }

    /// Started without an agent: the user picks one first.
    pub fn pick_first_agent(&mut self, now: Instant) {
        self.stage = Stage::Picking;
        self.since = now;
        self.choose_agent();
    }

    fn agent_picker(&mut self) -> (Picker, bool) {
        let (mut shown, mut note) = self.agents.list();
        let handoff = self.agents.handing_off;
        if handoff {
            shown.retain(|choice| choice.command != self.command);
            if shown.is_empty() && (!self.agents.server || note.is_none()) {
                note = Some("No other agent available in this folder".into());
            }
        }
        let waiting = note.as_deref() == Some(LOOKING);
        let first_run = !waiting
            && self.stage == Stage::Picking
            && !self.agents.server
            && shown.iter().all(|choice| choice.unavailable.is_some());
        if first_run {
            if let Some(command) = self.agents.demo.clone() {
                shown.push(AgentChoice {
                    id: DEMO.to_string(),
                    name: "Try the demo".to_string(),
                    command,
                    cloud: false,
                    unavailable: None,
                });
            }
            shown.extend(self.agents.missing.iter().cloned());
        }
        let mut items: Vec<_> = shown
            .iter()
            .enumerate()
            .map(|(at, choice)| {
                let place = if choice.cloud { "cloud" } else { "local" };
                Item {
                    label: choice.name.clone(),
                    detail: match &choice.unavailable {
                        _ if choice.id == DEMO => "scripted · no login, no model".to_string(),
                        Some(why) => format!("{place} · {why}"),
                        None => place.to_string(),
                    },
                    hidden: choice.id.clone(),
                    current: choice.command == self.command,
                    action: Action::Agent(at, handoff.then_some(true)),
                }
            })
            .collect();
        let startable = shown.iter().any(|choice| choice.unavailable.is_none());
        self.agents.shown = shown;
        if first_run {
            items.insert(
                0,
                Item {
                    label: "Connect to a server".to_string(),
                    detail: "address and API key".to_string(),
                    hidden: "connect".to_string(),
                    current: false,
                    action: Action::Connect,
                },
            );
        }
        let note = match note {
            _ if first_run => Some(
                "No agent can start here. Connect to a server, or install a local agent and open sub again."
                    .to_string(),
            ),
            Some(why) if self.stage == Stage::Picking => Some(format!("Alt+S sessions · {why}")),
            None if self.stage == Stage::Picking => {
                Some("Alt+S sessions · Esc for commands".to_string())
            }
            note => note,
        };
        let note = if self.agents.active.is_empty() {
            note
        } else {
            Some(format!(
                "{} · {}",
                self.agents.active,
                note.unwrap_or_default()
            ))
        };
        let mut picker = if handoff {
            Picker::new("Hand off to", "preview", items)
        } else {
            Picker::new("Agent", "start", items)
        };
        if let Some(note) = note {
            picker = picker.note(note);
        }
        (picker, startable)
    }

    fn ask_for_agents(&mut self) {
        let Some(command) = self.agents.cloud.clone() else {
            return;
        };
        if !self.agents.server || self.agents.asking {
            return;
        }
        let requested = self.agents.page;
        self.agents.asking = true;
        self.spawn(async move {
            let found = match server::read(SERVER_WAIT).await {
                Ok(reading) => match reading.me {
                    Ok(me) => Ok(cloud_choices(&me, &command)),
                    Err(error) => Err(server::why(&error)),
                },
                Err(error) => Err(error),
            };
            Task::Then(Box::new(move |app, _| {
                if app.agents.page == requested {
                    app.agents_found(found);
                }
            }))
        });
    }

    fn agents_found(&mut self, found: Result<Vec<AgentChoice>, String>) {
        self.agents.asking = false;
        self.agents.found = Some(found);
        self.refresh_agent_picker();
    }

    fn refresh_agent_picker(&mut self) {
        let open = self.page.as_ref().map(|page| page.id);
        if open.is_none() || open != self.agents.page {
            return;
        }
        let (fresh, _) = self.agent_picker();
        if let Some(picker) = self.page.as_mut().and_then(Page::picker_mut) {
            picker.refill(fresh);
        }
    }

    /// Asks whether the conversation goes along, when there is one and
    /// `handover` is not yet known.
    pub fn agent_chosen(&mut self, at: usize, handover: Option<bool>, now: Instant) {
        let Some(choice) = self.agents.shown.get(at).cloned() else {
            return;
        };
        if let Some(why) = &choice.unavailable {
            if let Some(picker) = self.page.as_mut().and_then(Page::picker_mut) {
                picker.fail(format!("{} cannot start: {why}", choice.name));
            }
            return;
        }
        if choice.command == self.command && self.connection.is_some() {
            self.page = None;
            return self.say(
                format!("Already on {}", choice.name),
                theme::DIM,
                now,
                HINT_TIME,
            );
        }
        let written = self
            .blocks()
            .iter()
            .any(|block| matches!(block.kind, sub_core::BlockKind::User(_)));
        let handover = match handover {
            Some(handover) => handover,
            None if !written || self.phase() != Phase::Idle => false,
            None => {
                let items = [
                    ("Start fresh", false),
                    ("Hand over this conversation", true),
                ]
                .into_iter()
                .map(|(label, handover)| Item {
                    label: label.to_string(),
                    detail: String::new(),
                    hidden: String::new(),
                    current: false,
                    action: Action::Agent(at, Some(handover)),
                })
                .collect();
                let picker = Picker::new(format!("Switch to {}", choice.name), "choose", items);
                self.show_page(|id| Page::picker(id, picker));
                return;
            }
        };
        if handover {
            if !self.can_handoff(now) {
                return;
            }
            return self.review_handoff(at, true, now);
        }
        self.page = None;
        self.handover = None;
        self.switch_agent(choice, now);
    }

    /// Shows what the next agent will be told. The Host first writes what
    /// was said for it to look things up in: here, and with `project` in
    /// this folder's other conversations.
    pub fn review_handoff(&mut self, at: usize, project: bool, now: Instant) {
        self.page = None;
        let Some(choice) = self.agents.shown.get(at).cloned() else {
            return;
        };
        if !self.can_handoff(now) {
            return;
        }
        if self.handover_text().is_empty() {
            return self.warn("No shareable messages. Use /agent to start fresh", now);
        }
        let host = self
            .connection
            .clone()
            .filter(|connection| connection.caps().host_handoff());
        let (Some(connection), Some(status)) = (host, self.snapshot()) else {
            return self.preview_handoff(at, &choice, None, now);
        };
        let id = status.session_id.clone();
        let params = json!({
            "sessionId": id, "generation": status.generation, "project": project,
        });
        self.agents.reviews += 1;
        let review = self.agents.reviews;
        self.say("Collecting what was said", theme::DIM, now, HINT_TIME);
        self.spawn(async move {
            let answer = connection.ext_request(HANDOFF, params).await;
            Task::Then(Box::new(move |app, now| {
                let same = app.agents.reviews == review
                    && app.agents.shown.get(at).map(|c| &c.command) == Some(&choice.command)
                    && app.session.as_ref().is_some_and(|s| s.session_id() == &id);
                // Something else was opened meanwhile.
                if !same || app.page.is_some() || !app.can_handoff(now) {
                    return;
                }
                let history = answer.map_err(|e| one_line(&e.message)).and_then(|made| {
                    let path = made["path"].as_str().ok_or("no path in the answer")?;
                    let count = made["conversations"].as_u64().unwrap_or(1);
                    Ok((crate::handoff::history(path, count), project))
                });
                match history {
                    Ok(history) => app.preview_handoff(at, &choice, Some(history), now),
                    Err(why) => {
                        app.preview_handoff(at, &choice, None, now);
                        app.warn(format!("Only these excerpts go along: {why}"), now);
                    }
                }
            }))
        });
    }

    fn preview_handoff(
        &mut self,
        at: usize,
        choice: &AgentChoice,
        history: Option<(String, bool)>,
        now: Instant,
    ) {
        let mut text = self.handover_text();
        if text.is_empty() {
            return self.warn("No shareable messages. Use /agent to start fresh", now);
        }
        let place = if choice.cloud { "cloud" } else { "local" };
        let id = choice.id.strip_prefix("local:").unwrap_or(&choice.id);
        let name = one_line(&choice.name);
        let mut title = format!("Handoff preview · {place} · {name}");
        if !name.eq_ignore_ascii_case(id) {
            title.push_str(&format!(" ({id})"));
        }
        let mut other = None;
        if let Some((history, project)) = history {
            text.push_str(&history);
            let label = if project {
                "this conversation only"
            } else {
                "add earlier ones"
            };
            other = Some((label, Action::Review(at, !project)));
        }
        let preview = text.clone();
        let mut reader = Reader::new(
            title,
            Box::new(move |width| sub_render::plain(&preview, width)),
        )
        .preview(format!("{place}:{id}"), Action::Handoff(at, text));
        if let Some((label, action)) = other {
            reader = reader.or(label, action);
        }
        self.hint = None;
        self.show_page(|id| Page::reader(id, reader));
    }

    /// Handoff copies a completed conversation, never a running command or
    /// a pending permission. Foreground changes alone may use background mode.
    fn can_handoff(&mut self, now: Instant) -> bool {
        if self.stage == Stage::Open
            && self.session.is_some()
            && self.phase() == Phase::Idle
            && self.dialog.is_none()
            && !self.shell_running()
            && self.queued().is_empty()
        {
            return true;
        }
        self.page = None;
        self.warn(
            "Finish this turn and any queued work before handing off",
            now,
        );
        false
    }

    /// `shown` is frozen on leaving the destination picker. A later cloud
    /// discovery response cannot change the selected destination or payload.
    pub fn confirm_handoff(&mut self, at: usize, text: String, now: Instant) {
        self.page = None;
        let Some(choice) = self.agents.shown.get(at).cloned() else {
            return;
        };
        if choice.command == self.command || choice.unavailable.is_some() || !self.can_handoff(now)
        {
            return;
        }
        // Title, divider, one visible line and the two confirmation rows.
        if self.screen.area.height < 5 {
            return self.warn("Enlarge the terminal and review the handoff again", now);
        }
        // The excerpts come first, then where the files are.
        let excerpts = self.handover_text();
        if excerpts.is_empty() || !text.starts_with(&excerpts) {
            return self.warn("Conversation changed. Run /handoff to review again", now);
        }
        self.handover = Some(text);
        self.switch_agent(choice, now);
    }

    /// The first list was closed without a choice.
    pub(super) fn no_agent_chosen(&mut self) {
        let text = if self.agents.is_empty() {
            nothing_starts()
        } else {
            "No agent is running. Type /agent to choose one".to_string()
        };
        self.lobby.notice(NoticeLevel::Info, text);
    }

    fn handover_text(&self) -> String {
        crate::handoff::summary(self.blocks())
    }

    fn switch_agent(&mut self, choice: AgentChoice, now: Instant) {
        let first = self.stage == Stage::Picking;
        let note = if self.handover.is_some() {
            format!(
                "Switching to {} · notes go with your next message",
                choice.name
            )
        } else {
            format!("Switching to {}", choice.name)
        };
        self.navigate(
            super::host::Destination::Open(choice.command, crate::Start::New),
            now,
        );
        if !first && self.transitioning() {
            self.say(note, theme::OK, now, HINT_TIME);
        }
    }
}

/// What to do when no agent can start.
fn nothing_starts() -> String {
    "No agent can start here. Run sub login to connect or install a local ACP agent.".to_string()
}

#[cfg(test)]
mod tests {

    #[test]
    fn only_plain_names_become_commands() {
        for name in ["claude", "codex", "gemini-25", "qoder_cli"] {
            assert!(sub_wire::proto::valid_agent_name(name).is_ok(), "{name}");
        }
        for name in [
            "",
            "-rf",
            "--server=evil",
            "local:claude",
            "a b",
            "x\u{1b}[2J",
            "../x",
            &"a".repeat(65),
        ] {
            assert!(sub_wire::proto::valid_agent_name(name).is_err(), "{name:?}");
        }
    }
}

#[cfg(test)]
mod handoff_regression {
    use super::*;
    use acp_client::schema as acp;
    use sub_core::{Message, Session};

    #[test]
    fn handoff_excludes_credentials_and_tool_reports() {
        let (tx, _rx) = tokio::sync::mpsc::unbounded_channel();
        let mut app = App::new(
            AgentCommand::default(),
            "/project".into(),
            crate::Start::New,
            tx,
            Instant::now(),
        );
        let mut session = Session::new(acp::SessionId::new("source"));
        let _ = session.submit_shell("echo private-shell".to_owned());
        session.shell_output("very-private-output");
        let _ =
            session.shell_finished(sub_core::ShellState::Exited(Some(0)), "shell output".into());
        let _ = session.submit(Message::from(
            "review tests\nAuthorization: Bearer hidden-value",
        ));
        app.session = Some(session);
        let text = app.handover_text();
        assert!(text.contains("review tests"));
        assert!(
            !text.contains("hidden-value") && !text.contains("private"),
            "{text}"
        );
    }
}

#[cfg(test)]
mod discovery_tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn pty_only_agents_are_not_offered_as_working_acp_sessions() {
        let me: MeResponse = serde_json::from_value(json!({"agents":[
            {"name":"pi","allowed":true,"ready":true,"acp":false},
            {"name":"custom","allowed":true,"ready":true,"acp":true},
            {"name":"other","allowed":true,"ready":true},
            {"name":"claude","allowed":true,"ready":true},
            {"name":"codex","allowed":true,"ready":true,"acp":false}
        ]}))
        .expect("status");
        let command: CloudCommand = Arc::new(|_| AgentCommand::default());
        let choices = cloud_choices(&me, &command);
        for (c, enabled) in choices.iter().zip([false, true, false, true, false]) {
            assert_eq!(c.unavailable.is_none(), enabled, "{}", c.name);
        }
    }
}
