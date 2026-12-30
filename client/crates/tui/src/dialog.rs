//! Questions that take the place of the composer.

use std::time::{Duration, Instant};

use acp_client::{PendingRequestId, schema as acp};
use crossterm::event::{KeyCode, KeyEvent, KeyModifiers};
use ratatui::style::Style;
use ratatui::text::{Line, Span};
use sub_core::{ToolCall, ToolContent};

use crate::choices::{Choice, Choices, one_line};
use crate::form::Form;
use crate::questions::Questions;
use crate::{blocks, theme};

/// How long a new dialog ignores keys, and how long typing must have paused:
/// keys meant for the composer must never answer a question.
const SETTLE: Duration = Duration::from_millis(600);
const QUIET: Duration = Duration::from_millis(350);

/// Keeps a dialog closed to keys until the user had a chance to see it.
#[derive(Debug, Default)]
pub struct Guard {
    /// When the dialog first reached the screen.
    shown: Option<Instant>,
    last_key: Option<Instant>,
    after_resize: bool,
}

impl Guard {
    pub fn painted(&mut self, now: Instant) {
        self.shown.get_or_insert(now);
    }

    /// The answers and the rows a click targets may have moved.
    pub fn resized(&mut self) {
        self.shown = None;
        self.after_resize = true;
    }

    /// Only a brand-new dialog may have interrupted a draft in progress.
    /// After a resize, early keys may contain the user's reply to a form.
    pub fn key_for_draft(&mut self, now: Instant) -> bool {
        self.last_key = Some(now);
        !self.after_resize
    }

    /// When the dialog accepts answers; `None` before it was painted.
    pub fn opens(&self) -> Option<Instant> {
        let settled = self.shown? + SETTLE;
        Some(
            self.last_key
                .map_or(settled, |key| settled.max(key + QUIET)),
        )
    }

    pub fn open(&self, now: Instant) -> bool {
        self.opens().is_some_and(|at| now >= at)
    }
}

/// What a dialog wants to show, before it is fitted to the screen.
#[derive(Debug, Default)]
pub struct Panel {
    /// What the question is about; scrolls when it is long.
    pub detail: Vec<Line<'static>>,
    /// What can be answered; always visible.
    pub answers: Vec<Line<'static>>,
    /// The row of `answers` that must be in view.
    pub focus: Option<usize>,
    /// The terminal cursor, as row of `answers` and column.
    pub cursor: Option<(usize, u16)>,
    pub help: String,
}

#[derive(Debug)]
pub enum Dialog {
    Permission(Box<Permission>),
    Form(Form),
    Questions(Box<Questions>),
    Url(Url),
    Auth(Auth),
}

#[derive(Debug, PartialEq)]
pub enum Answer {
    Permission(acp::PermissionOptionId),
    Elicitation(acp::ElicitationAction),
    OpenUrl(String),
    Authenticate(acp::AuthMethodId),
}

impl Dialog {
    /// The agent's request this answers; `None` for our own questions.
    pub fn request(&self) -> Option<PendingRequestId> {
        match self {
            Self::Permission(dialog) => Some(dialog.id),
            Self::Form(form) => Some(form.id),
            Self::Questions(questions) => Some(questions.id),
            Self::Url(dialog) => Some(dialog.id),
            Self::Auth(_) => None,
        }
    }

    pub fn key(&mut self, key: &KeyEvent) -> Option<Answer> {
        match self {
            Self::Permission(dialog) => dialog.key(key),
            Self::Form(form) => form.key(key).map(Answer::Elicitation),
            Self::Questions(questions) => questions.key(key).map(Answer::Elicitation),
            Self::Url(dialog) => dialog.key(key),
            Self::Auth(dialog) => dialog.key(key),
        }
    }

    pub fn paste(&mut self, text: &str) {
        match self {
            Self::Form(form) => form.paste(text),
            Self::Questions(questions) => questions.paste(text),
            _ => {}
        }
    }

    /// A click on the answer with this number.
    pub fn click(&mut self, digit: char) -> Option<Answer> {
        match self {
            // Its keys may be going into a text.
            Self::Questions(questions) => questions.click(digit).map(Answer::Elicitation),
            Self::Form(_) => None,
            _ => self.key(&KeyEvent::new(KeyCode::Char(digit), KeyModifiers::NONE)),
        }
    }

    /// The rows of the panel that a click can pick, once `rows` are shown.
    pub fn show(&mut self, rows: std::ops::Range<usize>) -> Vec<(usize, char)> {
        if let Self::Questions(questions) = self {
            return questions.show(rows).collect();
        }
        let choices = self.choices();
        choices.map_or_else(Vec::new, |choices| choices.show(rows).collect())
    }

    pub fn choices(&mut self) -> Option<&mut Choices> {
        match self {
            Self::Permission(dialog) => Some(&mut dialog.choices),
            Self::Url(dialog) => Some(&mut dialog.choices),
            Self::Auth(dialog) if dialog.busy.is_none() => Some(&mut dialog.choices),
            Self::Auth(_) | Self::Form(_) | Self::Questions(_) => None,
        }
    }

    /// `muted` while answers are not accepted yet.
    pub fn panel(&mut self, width: u16, muted: bool) -> Panel {
        match self {
            Self::Permission(dialog) => dialog.panel(width, muted),
            Self::Form(form) => form.panel(width),
            Self::Questions(questions) => questions.panel(width, muted),
            Self::Url(dialog) => dialog.panel(width, muted),
            Self::Auth(dialog) => dialog.panel(width, muted),
        }
    }
}

#[derive(Debug)]
pub struct Permission {
    id: PendingRequestId,
    call: ToolCall,
    options: Vec<acp::PermissionOptionId>,
    choices: Choices,
    /// The whole raw input, also what the rest of the dialog says already.
    show_input: bool,
    /// Detail lines for a width; large diffs are too slow to redo per frame.
    detail: Option<(u16, Vec<Line<'static>>)>,
}

impl Permission {
    /// `call` is the tool call with everything known about it.
    pub fn new(id: PendingRequestId, call: ToolCall, options: &[acp::PermissionOption]) -> Self {
        Self {
            id,
            options: options
                .iter()
                .map(|option| option.option_id.clone())
                .collect(),
            choices: Choices::new(
                options
                    .iter()
                    .map(|option| Choice::new(option.name.clone()))
                    .collect(),
            ),
            show_input: false,
            call,
            detail: None,
        }
    }

    fn key(&mut self, key: &KeyEvent) -> Option<Answer> {
        if key.code == KeyCode::Char('o') && key.modifiers == KeyModifiers::CONTROL {
            self.show_input = !self.show_input;
            self.detail = None;
            return None;
        }
        let index = self.choices.key(key)?;
        self.options.get(index).cloned().map(Answer::Permission)
    }

    fn panel(&mut self, width: u16, muted: bool) -> Panel {
        let detail = match self.detail.take_if(|(known, _)| *known == width) {
            Some((_, lines)) => lines,
            None => self.lines(width),
        };
        self.detail = Some((width, detail.clone()));
        let question = match self.call.kind {
            acp::ToolKind::Edit => "Do you want to make this change?",
            acp::ToolKind::Delete => "Do you want to delete this?",
            acp::ToolKind::Execute => "Do you want to run this command?",
            _ => "Do you want to proceed?",
        };
        let mut answers = vec![Line::default()];
        answers.extend(sub_render::plain(question, width));
        let focus = self.choices.append(&mut answers, width, muted);
        let help = if self.call.raw_input == self.news() {
            fitting(width, &CHOOSE)
        } else {
            let [long, medium, short, last] = CHOOSE;
            let hints = [
                &format!("{long} · ctrl+o raw input"),
                &format!("{medium} · ctrl+o raw input"),
                &format!("{short} · ctrl+o raw"),
                short,
                last,
            ];
            fitting(width, &hints)
        };
        Panel {
            detail,
            answers,
            focus,
            cursor: None,
            help,
        }
    }

    /// The raw input without what the dialog shows in full anyway: a diff,
    /// or a value that is exactly the title. Anything else must be seen.
    fn news(&self) -> Option<serde_json::Value> {
        let mut input = self.call.raw_input.clone()?;
        if has_diff(&self.call) {
            return None;
        }
        if let Some(map) = input.as_object_mut() {
            let before = map.len();
            // Text that loses characters on the screen shows less.
            let title = self.call.title.as_str();
            let texts = self
                .call
                .content
                .iter()
                .filter_map(|content| match content {
                    ToolContent::Text(text) => Some(text.as_str()),
                    _ => None,
                });
            let said: Vec<&str> = std::iter::once(title)
                .chain(texts)
                .filter(|text| sub_render::sanitize(text) == *text)
                .collect();
            map.retain(|_, value| !value.as_str().is_some_and(|value| said.contains(&value)));
            if map.is_empty() && before > 0 {
                return None;
            }
        }
        Some(input)
    }

    fn lines(&self, width: u16) -> Vec<Line<'static>> {
        let call = &self.call;
        let label = match call.kind {
            acp::ToolKind::Read => "Read",
            acp::ToolKind::Edit => "Edit",
            acp::ToolKind::Delete => "Delete",
            acp::ToolKind::Move => "Move",
            acp::ToolKind::Search => "Search",
            acp::ToolKind::Execute => "Run command",
            acp::ToolKind::Fetch => "Fetch",
            acp::ToolKind::SwitchMode => "Change mode",
            _ => "Tool use",
        };
        let mut lines = Vec::new();
        if !call.title.starts_with(&format!("{label} ")) {
            lines.push(Line::styled(label, theme::SELECTED));
        }
        lines.extend(blocks::styled(
            sub_render::plain(&call.title, width),
            theme::BOLD,
        ));
        for (path, line) in &call.locations {
            let at = line.map_or(String::new(), |line| format!(":{line}"));
            lines.extend(blocks::styled(
                sub_render::plain(&format!("{path}{at}"), width),
                theme::DIM,
            ));
        }
        for content in &call.content {
            lines.push(Line::default());
            lines.extend(match content {
                ToolContent::Text(text) => sub_render::plain(text, width),
                ToolContent::Diff { path, old, new } => {
                    sub_render::diff(path, old.as_deref(), new, width)
                }
                ToolContent::Other(text) => {
                    blocks::styled(sub_render::plain(text, width), theme::DIM)
                }
            });
        }
        let input = if self.show_input {
            call.raw_input.clone()
        } else {
            self.news()
        };
        if let Some(input) = input {
            lines.push(Line::default());
            lines.extend(blocks::section("Input", &blocks::value_text(&input), width));
        }
        lines
    }
}

/// The first of these that fits; the last one if none does.
pub fn fitting(width: u16, hints: &[&str]) -> String {
    let fits = |hint: &&&str| crate::editor::columns(hint) <= width;
    let hint = hints.iter().find(fits).or(hints.last());
    hint.copied().unwrap_or_default().to_string()
}

const CHOOSE: [&str; 4] = [
    "press a number, or ↑/↓ and enter · esc to cancel",
    "↑/↓ and enter · esc to cancel",
    "↑/↓ enter · esc cancel",
    "esc cancel",
];

fn has_diff(call: &ToolCall) -> bool {
    call.content
        .iter()
        .any(|content| matches!(content, ToolContent::Diff { .. }))
}

/// A request to visit a web page.
#[derive(Debug)]
pub struct Url {
    id: PendingRequestId,
    message: String,
    url: String,
    choices: Choices,
}

impl Url {
    /// `None` for an address that must not be opened.
    pub fn new(id: PendingRequestId, message: &str, url: &str) -> Option<Self> {
        is_web_address(url).then(|| Self {
            id,
            message: message.to_string(),
            url: url.to_string(),
            choices: Choices::new(
                ["Open in the browser", "I will open it myself", "Decline"]
                    .map(Choice::new)
                    .into(),
            ),
        })
    }

    fn key(&mut self, key: &KeyEvent) -> Option<Answer> {
        Some(match self.choices.key(key)? {
            0 => Answer::OpenUrl(self.url.clone()),
            1 => Answer::Elicitation(accept_url()),
            _ => Answer::Elicitation(acp::ElicitationAction::Decline),
        })
    }

    fn panel(&mut self, width: u16, muted: bool) -> Panel {
        let mut detail = vec![Line::styled("Open a web page", theme::SELECTED)];
        detail.extend(sub_render::plain(&self.message, width));
        detail.push(Line::default());
        detail.extend(blocks::styled(
            sub_render::plain(&self.url, width),
            theme::BOLD,
        ));
        let mut answers = vec![Line::default()];
        let focus = self.choices.append(&mut answers, width, muted);
        Panel {
            detail,
            answers,
            focus,
            cursor: None,
            help: fitting(width, &CHOOSE),
        }
    }
}

pub fn accept_url() -> acp::ElicitationAction {
    acp::ElicitationAction::Accept(acp::ElicitationAcceptAction::new())
}

/// A complete, printable http(s) address without a user name, which would
/// make it look like another site.
pub fn is_web_address(url: &str) -> bool {
    let Some(rest) = ["https://", "http://"]
        .iter()
        .find_map(|scheme| url.strip_prefix(scheme))
    else {
        return false;
    };
    let host = rest.split(['/', '?', '#']).next().unwrap_or_default();
    !host.is_empty()
        && !host.contains('@')
        && url
            .chars()
            .all(|c| c.is_ascii_graphic() && !matches!(c, '"' | '\\' | '<' | '>' | '`'))
}

/// The choice of how to log in to the agent.
#[derive(Debug)]
pub struct Auth {
    agent: String,
    methods: Vec<acp::AuthMethod>,
    choices: Choices,
    pub error: Option<String>,
    /// The method being used now.
    pub busy: Option<String>,
}

impl Auth {
    pub fn new(agent: String, methods: &[acp::AuthMethod], error: Option<String>) -> Self {
        let choices = methods
            .iter()
            .map(|method| match method {
                acp::AuthMethod::Agent(method) => Choice::new(method.name.clone()),
                other => Choice {
                    label: format!("{} (not supported here yet)", other.name()),
                    disabled: true,
                },
            })
            .collect();
        Self {
            agent,
            methods: methods.to_vec(),
            choices: Choices::new(choices),
            error,
            busy: None,
        }
    }

    fn key(&mut self, key: &KeyEvent) -> Option<Answer> {
        if self.busy.is_some() {
            return None;
        }
        let method = self.methods.get(self.choices.key(key)?)?;
        self.busy = Some(method.name().to_string());
        self.error = None;
        Some(Answer::Authenticate(method.id().clone()))
    }

    fn panel(&mut self, width: u16, muted: bool) -> Panel {
        let title = format!("{} needs you to log in", one_line(&self.agent));
        let mut detail = blocks::styled(sub_render::plain(&title, width), theme::SELECTED);
        for method in &self.methods {
            if let Some(description) = method.description() {
                let text = format!("{}: {description}", one_line(method.name()));
                detail.extend(blocks::styled(sub_render::plain(&text, width), theme::DIM));
            }
        }
        if let Some(error) = &self.error {
            detail.push(Line::default());
            detail.extend(blocks::styled(
                sub_render::plain(error, width),
                theme::ERROR,
            ));
        }
        let mut answers = vec![Line::default()];
        if let Some(name) = &self.busy {
            answers.push(Line::from(Span::styled(
                format!("Logging in with {}…", one_line(name)),
                Style::new(),
            )));
            return Panel {
                detail,
                answers,
                help: "esc to go back".to_string(),
                ..Panel::default()
            };
        }
        let focus = self.choices.append(&mut answers, width, muted);
        Panel {
            detail,
            answers,
            focus,
            cursor: None,
            help: fitting(
                width,
                &[
                    "press a number, or ↑/↓ and enter · ctrl+c twice to quit",
                    "↑/↓ enter · ctrl+c twice to quit",
                    "ctrl+c twice to quit",
                ],
            ),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn typing_keeps_a_new_dialog_closed() {
        let start = Instant::now();
        let at = |ms| start + Duration::from_millis(ms);
        let mut guard = Guard::default();
        assert!(!guard.open(at(10_000)), "never painted");
        guard.painted(at(0));
        assert!(!guard.open(at(599)));
        assert!(guard.key_for_draft(at(590)));
        assert!(!guard.open(at(900)));
        assert!(guard.key_for_draft(at(900)));
        assert!(!guard.open(at(1249)));
        assert!(guard.open(at(1250)));
    }

    #[test]
    fn only_plain_web_addresses_can_be_opened() {
        assert!(is_web_address("https://example.com/a?b=c#d"));
        for bad in [
            "file:///etc/passwd",
            "javascript:alert(1)",
            "https://",
            "https://bank.com@evil.example/",
            "https://example.com/\u{202e}",
            "https://example.com/ --flag",
            "-https://example.com",
        ] {
            assert!(!is_web_address(bad), "{bad}");
        }
    }

    fn shown(call: ToolCall) -> String {
        let id = PendingRequestId(1);
        let mut dialog = Permission::new(id, call, &[]);
        let panel = dialog.panel(80, false);
        let lines = panel.detail.iter().map(ToString::to_string);
        lines.chain([panel.help]).collect::<Vec<_>>().join("\n")
    }

    /// The way out was cut off first in a narrow window.
    #[test]
    fn every_dialog_says_at_any_width_how_to_leave_it() {
        let mut call = ToolCall::new("t");
        call.title = "Edit a.txt".into();
        call.raw_input = Some(serde_json::json!({"a": 1}));
        call.content = vec![ToolContent::Diff {
            path: "a".into(),
            old: None,
            new: "b".into(),
        }];
        let mut permission = Permission::new(PendingRequestId(1), call, &[]);
        let mut url = Url::new(PendingRequestId(1), "hi", "https://example.com").expect("url");
        for width in 10..90 {
            for help in [
                permission.panel(width, false).help,
                url.panel(width, false).help,
            ] {
                assert!(help.contains("esc"), "{width}: {help}");
                assert!(crate::editor::columns(&help) <= width, "{width}: {help}");
            }
        }
        assert!(permission.panel(48, false).help.contains("ctrl+o"));
    }

    /// Claude sends the description of a command as its content as well.
    #[test]
    fn a_dialog_does_not_say_the_description_twice() {
        let mut call = ToolCall::new("t");
        call.kind = acp::ToolKind::Execute;
        call.title = "cargo test".into();
        call.content = vec![ToolContent::Text("Run the tests".into())];
        call.raw_input = Some(serde_json::json!(
            {"command": "cargo test", "description": "Run the tests"}));
        let count = shown(call.clone()).matches("Run the tests").count();
        assert_eq!(count, 1);
        // What is not the same stays.
        call.raw_input = Some(serde_json::json!(
            {"command": "cargo test", "description": "Run the tests", "timeout": 5}));
        assert!(shown(call).contains("timeout"));
    }

    #[test]
    fn a_dialog_repeats_only_what_the_title_does_not_say() {
        let ask = |title: &str, input| {
            let mut call = ToolCall::new("t");
            call.title = title.into();
            call.raw_input = Some(input);
            shown(call)
        };
        let same = ask("rm -rf dist", serde_json::json!({"command": "rm -rf dist"}));
        assert_eq!(same.matches("rm -rf dist").count(), 1, "{same}");
        assert!(same.contains("ctrl+o raw input"), "{same}");

        // A title may shorten or hide what really runs.
        let more = ask(
            "rm -rf dist",
            serde_json::json!({"command": "rm -rf dist", "cwd": "/srv"}),
        );
        assert!(more.contains("/srv"), "{more}");
        let other = ask("ls", serde_json::json!({"command": "ls; rm -rf ~"}));
        assert!(other.contains("ls; rm -rf ~"), "{other}");
        let odd = "ls \u{202e}x";
        let odd = ask(odd, serde_json::json!({"command": odd}));
        assert!(odd.contains("Input"), "{odd}");
    }
}
