//! The screen behind `/settings`: every setting of the `config.toml` that the
//! Go client's launcher shows too. Verify secrets before saving them.

use std::path::PathBuf;

use crossterm::event::{KeyCode, KeyEvent, KeyModifiers};
use ratatui::style::Style;
use ratatui::text::{Line, Span};
use sub_api::{Api, ApiError};
use sub_wire::Secret;
use sub_wire::config::{self, ClientConfig, ConfigError};
use sub_wire::login::{self, Login};
use unicode_segmentation::UnicodeSegmentation;

use crate::choices::one_line;
use crate::composer;
use crate::editor::Editor;
use crate::page::{Panel, Reply, SignIn, Work};
use crate::theme;

const LABEL_COLUMNS: u16 = 22;
const AGENTS: &[&str] = &["claude", "codex", "gemini", "opencode", "pi", "agy"];
const PROFILES: &[&str] = &["auto", "claude", "codex", "gemini", "pi", "generic"];

type Get = fn(&ClientConfig) -> String;
type Set = fn(&mut ClientConfig, &str) -> Result<(), String>;

#[derive(Clone, Copy)]
enum Kind {
    Text(Get, Set),
    Secret(fn(&ClientConfig) -> &Secret, Set),
    List(fn(&mut ClientConfig) -> &mut Vec<String>),
    Switch(fn(&mut ClientConfig) -> &mut bool),
    Choice(&'static [&'static str], Get, Set),
    /// Cloud sync: on with the password of the portal.
    Sync,
}

struct Field {
    section: &'static str,
    label: &'static str,
    help: &'static str,
    /// A variable that overrides the file.
    env: Option<&'static str>,
    kind: Kind,
}

const fn field(
    section: &'static str,
    label: &'static str,
    help: &'static str,
    kind: Kind,
) -> Field {
    Field {
        section,
        label,
        help,
        env: None,
        kind,
    }
}

const FIELDS: &[Field] = &[
    Field {
        env: Some("SUB2AGENT_SERVER"),
        ..field(
            "Connection",
            "server",
            "sub2agentd address, e.g. https://sub2agent.example.com",
            Kind::Text(
                |c| c.server.clone(),
                |c, v| {
                    config::valid_server(v).map_err(|e| e.to_string())?;
                    c.override_identity(Some(v.into()), None);
                    Ok(())
                },
            ),
        )
    },
    Field {
        env: Some("SUB2AGENT_TOKEN"),
        ..field(
            "Connection",
            "token",
            "login string (sublogin_...) or API key (sub_k_...) from the portal's API keys",
            Kind::Secret(
                |c| &c.token,
                |c, v| {
                    if v.contains(char::is_whitespace) {
                        return Err("a key has no spaces".to_string());
                    }
                    c.override_identity(None, Some(v.into()));
                    Ok(())
                },
            ),
        )
    },
    field(
        "Connection",
        "default_agent",
        "the agent that is started when none is named",
        Kind::Choice(
            AGENTS,
            |c| c.default_agent.clone(),
            |c, v| {
                c.default_agent = v.to_string();
                Ok(())
            },
        ),
    ),
    field(
        "Connection",
        "keepalive",
        "ping interval; three silent intervals reconnect (empty: 20s)",
        Kind::Text(
            |c| c.keepalive.clone(),
            |c, v| {
                config::valid_keepalive(v).map_err(|e| e.to_string())?;
                c.keepalive = v.to_string();
                Ok(())
            },
        ),
    ),
    field(
        "Terminal",
        "predict",
        "local echo prediction for PTY sessions",
        Kind::Choice(
            &["adaptive", "always", "never"],
            |c| c.terminal.predict.as_str().to_string(),
            |c, v| {
                c.terminal.predict = v.parse().map_err(|e: ConfigError| e.to_string())?;
                Ok(())
            },
        ),
    ),
    field(
        "Terminal",
        "auto_update",
        "install new versions by itself, when npm installed this one",
        Kind::Choice(
            &["on", "off"],
            |c| on_off(c.tui.auto_update != Some(false)).to_string(),
            |c, v| {
                // Clients up to 0.2.2 refuse the key: write it only when needed.
                c.tui.auto_update = (v == "off").then_some(false);
                Ok(())
            },
        ),
    ),
    field(
        "Policy",
        "shell",
        "deny refuses every shell command the agent sends",
        Kind::Choice(
            &["allow", "deny"],
            |c| c.policy.shell.as_str().to_string(),
            |c, v| {
                c.policy.shell = v.parse().map_err(|e: ConfigError| e.to_string())?;
                Ok(())
            },
        ),
    ),
    field(
        "Policy",
        "deny_paths",
        "paths no tool may read or write, comma-separated",
        Kind::List(|c| &mut c.policy.deny_paths),
    ),
    field(
        "Policy",
        "add_dirs",
        "extra directories tools may use besides the project, comma-separated",
        Kind::List(|c| &mut c.policy.add_dirs),
    ),
    field(
        "Tools",
        "profile",
        "tool set shown to the agent; auto matches the agent",
        Kind::Choice(
            PROFILES,
            |c| c.tools.profile.clone(),
            |c, v| {
                c.tools.profile = v.to_string();
                Ok(())
            },
        ),
    ),
    field(
        "Project",
        "sync_instructions",
        "send CLAUDE.md / AGENTS.md and the like",
        Kind::Switch(|c| &mut c.project.sync_instructions),
    ),
    field(
        "Project",
        "sync_skills",
        "send project skills and commands",
        Kind::Switch(|c| &mut c.project.sync_skills),
    ),
    field(
        "Project",
        "sync_safe_settings",
        "send the safe part of project settings",
        Kind::Switch(|c| &mut c.project.sync_safe_settings),
    ),
    field(
        "Transcript",
        "mirror_local",
        "keep a local copy of every session transcript",
        Kind::Switch(|c| &mut c.transcript.mirror_local),
    ),
    field(
        "Transcript",
        "rewrite_tool_names",
        "rewrite remote tool names to native ones locally",
        Kind::Switch(|c| &mut c.transcript.rewrite_tool_names),
    ),
    field(
        "Transcript",
        "cloud sync",
        "keep transcripts encrypted on the server; enter asks for the portal password",
        Kind::Sync,
    ),
];

impl Field {
    /// The value as text; secrets only in part.
    fn shown(&self, config: &ClientConfig) -> String {
        match self.kind {
            Kind::Text(get, _) | Kind::Choice(_, get, _) => get(config),
            Kind::Secret(get, _) => masked(get(config).expose()),
            Kind::List(list) => list(&mut config.clone()).join(", "),
            Kind::Switch(switch) => on_off(*switch(&mut config.clone())).to_string(),
            Kind::Sync => on_off(config.transcript.sync).to_string(),
        }
    }

    fn set(&self, config: &mut ClientConfig, value: &str) -> Result<(), String> {
        match self.kind {
            Kind::Text(_, set) | Kind::Secret(_, set) | Kind::Choice(_, _, set) => {
                set(config, value)
            }
            Kind::List(list) => {
                *list(config) = value
                    .split(',')
                    .map(str::trim)
                    .filter(|item| !item.is_empty())
                    .map(str::to_string)
                    .collect();
                Ok(())
            }
            Kind::Switch(switch) => {
                *switch(config) = value == "on";
                Ok(())
            }
            Kind::Sync => {
                config.transcript.sync = value == "on";
                Ok(())
            }
        }
    }
}

fn on_off(on: bool) -> &'static str {
    if on { "on" } else { "off" }
}

/// Enough of a key to recognise it, never all of it.
fn masked(secret: &str) -> String {
    if secret.is_empty() {
        return "(not set)".to_string();
    }
    let count = secret.chars().count();
    let keep = if count <= 12 { count / 3 } else { 8 };
    let start: String = secret.chars().take(keep).collect();
    format!("{start}••••••")
}

pub struct Settings {
    path: PathBuf,
    /// What the file holds, without the environment.
    config: ClientConfig,
    at: usize,
    editor: Option<Editor>,
    note: Option<(String, Style)>,
    /// While waiting for a credential check, the page is read-only. Esc
    /// closes it and the page ID prevents its late result from being saved.
    signing_in: bool,
    pub work: Vec<Work>,
}

impl Settings {
    pub fn open() -> Result<Self, ConfigError> {
        let path = config::default_client_path()?;
        let config = config::read_client_file(&path)?;
        Ok(Self {
            path,
            config,
            at: 0,
            editor: None,
            note: None,
            signing_in: false,
            work: Vec::new(),
        })
    }

    fn field(&self) -> &'static Field {
        &FIELDS[self.at]
    }

    /// Leaves the value being edited; false if there is none.
    pub fn cancel_edit(&mut self) -> bool {
        self.editor.take().is_some()
    }

    pub fn step(&mut self, down: bool) {
        if self.editor.is_none() && !self.signing_in {
            let next = if down { 1 } else { FIELDS.len() - 1 };
            self.at = (self.at + next) % FIELDS.len();
            self.note = None;
        }
    }

    /// A click selects; on the selected setting it is like Enter.
    pub fn click(&mut self, index: usize) {
        if self.editor.is_some() || self.signing_in {
            return;
        }
        if self.at == index {
            self.enter();
        } else {
            self.at = index;
            self.note = None;
        }
    }

    pub fn paste(&mut self, text: &str) {
        if let Some(editor) = &mut self.editor {
            // One line; what a copied key has around it is not part of it.
            editor.insert(&text.trim().replace(['\r', '\n'], " "));
        }
    }

    pub fn key(&mut self, key: &KeyEvent) {
        if self.signing_in {
            return;
        }
        let sync = matches!(self.field().kind, Kind::Sync);
        if let Some(editor) = &mut self.editor {
            if key.code == KeyCode::Enter {
                if sync {
                    // A password may begin or end with a space.
                    let password = Secret::new(editor.text());
                    self.editor = None;
                    if !password.is_empty() {
                        self.sync(Some(password));
                    }
                    return;
                }
                let value = editor.text().trim().to_string();
                if matches!(self.field().kind, Kind::Secret(..)) {
                    // Empty input cannot erase a working sign-in. Use x to clear it.
                    self.editor = None;
                    self.verify_key(Secret::new(value));
                } else if self.save(&value) {
                    self.editor = None;
                }
            } else {
                composer::edit(editor, key);
            }
            return;
        }
        if !matches!(key.modifiers, KeyModifiers::NONE | KeyModifiers::SHIFT) {
            return;
        }
        match key.code {
            KeyCode::Up | KeyCode::BackTab => self.step(false),
            KeyCode::Down | KeyCode::Tab => self.step(true),
            KeyCode::Home => self.at = 0,
            KeyCode::End => self.at = FIELDS.len() - 1,
            KeyCode::Left => self.cycle(false),
            KeyCode::Right => self.cycle(true),
            KeyCode::Enter | KeyCode::Char(' ') => self.enter(),
            KeyCode::Char('x')
                if matches!(self.field().kind, Kind::Secret(..))
                    && !self.config.token.is_empty() =>
            {
                self.save("");
            }
            KeyCode::Char('x')
                if matches!(self.field().kind, Kind::Sync) && self.config.transcript.sync =>
            {
                self.sync(None);
            }
            _ => {}
        }
    }

    fn enter(&mut self) {
        let field = self.field();
        match field.kind {
            Kind::Text(..) | Kind::List(_) => {
                let mut editor = Editor::default();
                editor.set_text(&field.shown(&self.config));
                self.editor = Some(editor);
                self.note = None;
            }
            // Starts empty: the old key is not shown.
            Kind::Secret(..) | Kind::Sync => {
                self.editor = Some(Editor::default());
                self.note = None;
            }
            Kind::Switch(_) => {
                let on = field.shown(&self.config) == "on";
                self.save(on_off(!on));
            }
            Kind::Choice(..) => self.cycle(true),
        }
    }

    fn cycle(&mut self, forward: bool) {
        let Kind::Choice(choices, get, _) = self.field().kind else {
            return;
        };
        let current = get(&self.config);
        let next = match choices.iter().position(|choice| *choice == current) {
            Some(at) if forward => (at + 1) % choices.len(),
            Some(at) => (at + choices.len() - 1) % choices.len(),
            None => 0,
        };
        self.save(choices[next]);
    }

    /// Read the latest file before sending any secret and again on commit.
    /// An unrelated edit survives, a different sign-in aborts the operation.
    fn current(&self) -> Result<ClientConfig, String> {
        let current = config::read_client_file(&self.path).map_err(|e| e.to_string())?;
        if current.server != self.config.server
            || current.token != self.config.token
            || current.transcript.sync != self.config.transcript.sync
        {
            return Err("sign-in changed. Reopen /settings and retry".into());
        }
        Ok(current)
    }

    fn verify_key(&mut self, token: Secret) {
        if token.is_empty() {
            return;
        }
        let candidate = self.current().and_then(|mut cfg| {
            if token.expose().starts_with(login::PREFIX) {
                let login = Login::parse(token.expose()).map_err(|e| e.to_string())?;
                cfg.override_identity(Some(login.server), Some(login.key.expose().into()));
            } else {
                self.field().set(&mut cfg, token.expose())?;
            }
            // Verify against the address displayed in the file settings.
            // An override must neither redirect the key nor verify another one.
            let api = Api::new(&cfg).map_err(|e| e.to_string())?;
            Ok((api, cfg.server, cfg.token))
        });
        match candidate {
            Ok((api, server, token)) => {
                self.signing_in = true;
                self.note = Some(("Verifying API key…".into(), theme::DIM));
                self.work.push(Box::pin(async move {
                    Reply::Verified(api.me().await.map(|me| SignIn {
                        server,
                        token,
                        sync: me.sync,
                    }))
                }));
            }
            Err(error) => self.note = Some((format!("Not saved: {error}"), theme::ERROR)),
        }
    }

    /// Turns cloud sync on with the password of the portal, or off.
    fn sync(&mut self, password: Option<Secret>) {
        let candidate = self.current().and_then(|cfg| {
            let effective = config::load_client(&self.path).map_err(|e| e.to_string())?;
            if cfg.server != effective.server || cfg.token != effective.token {
                return Err(
                    "remove server and token overrides or save the active sign-in first".into(),
                );
            }
            Api::new(&cfg).map_err(|e| e.to_string())
        });
        match candidate {
            Ok(api) => {
                self.signing_in = true;
                self.note = Some(("Asking the server…".to_string(), theme::DIM));
                self.work.push(Box::pin(async move {
                    Reply::Sync(match password {
                        Some(password) => api.sync_on(password).await.map(|()| true),
                        None => match api.sync_off().await {
                            // A key the server does not know opens nothing.
                            Ok(()) | Err(ApiError::KeyRefused | ApiError::NotOffered) => Ok(false),
                            Err(error) => Err(error),
                        },
                    })
                }));
            }
            Err(error) => self.note = Some((format!("Not changed: {error}"), theme::ERROR)),
        }
    }

    pub fn answer(&mut self, answer: Reply) {
        if !self.signing_in {
            return;
        }
        let done = match (self.field().kind, answer) {
            (Kind::Secret(..), Reply::Verified(result)) => result.map(|new| {
                self.commit(true, |_, config| {
                    config.override_identity(Some(new.server), Some(new.token.expose().into()));
                    config.transcript.sync = new.sync;
                    Ok(())
                });
            }),
            (Kind::Sync, Reply::Sync(result)) => result.map(|on| {
                self.save(on_off(on));
            }),
            _ => return,
        };
        self.signing_in = false;
        if let Err(error) = done {
            let message = match error {
                ApiError::Refused(_) => "the password was refused".to_string(),
                other => other.to_string(),
            };
            self.note = Some((format!("Not saved: {message}"), theme::ERROR));
        }
    }

    /// Writes one setting, preserving the other values from the current file.
    fn save(&mut self, value: &str) -> bool {
        self.commit(false, |field, config| field.set(config, value))
    }

    fn commit(
        &mut self,
        signed_in: bool,
        change: impl FnOnce(&Field, &mut ClientConfig) -> Result<(), String>,
    ) -> bool {
        let field = self.field();
        let saved = self.current().and_then(|mut current| {
            change(field, &mut current)?;
            config::write_client(&self.path, &current).map_err(|e| e.to_string())?;
            Ok(current)
        });
        match saved {
            Ok(config) => {
                self.config = config;
                let shown = field.shown(&self.config);
                self.note = Some(match overridden(field) {
                    Some(env) => (
                        format!("Saved, but {env} overrides it in this terminal"),
                        theme::WARN,
                    ),
                    None if signed_in => (
                        format!("Saved · signed in to {}", one_line(&self.config.server)),
                        theme::OK,
                    ),
                    None => (
                        format!("Saved {} = {shown} · new sessions use it", field.label),
                        theme::OK,
                    ),
                });
                true
            }
            Err(error) => {
                self.note = Some((format!("Not saved: {error}"), theme::ERROR));
                false
            }
        }
    }

    pub fn panel(&mut self, width: u16) -> Panel {
        let room = width.saturating_sub(LABEL_COLUMNS + 3).max(1);
        let mut lines = Vec::new();
        let mut focus = None;
        let mut cursor = None;
        let mut section = "";
        for (index, field) in FIELDS.iter().enumerate() {
            if field.section != section {
                section = field.section;
                lines.push((None, Line::styled(format!(" {section}"), theme::BOLD)));
            }
            let selected = index == self.at;
            let (mark, style) = if selected {
                focus = Some(lines.len());
                (" ❯ ", theme::SELECTED)
            } else {
                ("   ", Style::new())
            };
            let label = format!("{mark}{:<1$}", field.label, usize::from(LABEL_COLUMNS));
            let mut spans = vec![Span::styled(label, style)];
            match &mut self.editor {
                Some(editor) if selected => {
                    let secret = matches!(field.kind, Kind::Secret(..) | Kind::Sync);
                    let (text, column) = window(editor, secret, room);
                    cursor = Some(3 + LABEL_COLUMNS + column);
                    spans.push(Span::raw(text));
                }
                _ => spans.extend(value(field, &self.config)),
            }
            if let Some(env) = overridden(field) {
                spans.push(Span::styled(format!("  ({env} overrides)"), theme::WARN));
            }
            lines.push((Some(index), Line::from(spans)));
        }
        let field = self.field();
        let keys = match (&self.editor, field.kind) {
            _ if self.signing_in => "esc cancel",
            (Some(_), Kind::Sync) => "password of the portal · enter turn on · esc cancel",
            (Some(_), _) => "enter save · esc cancel",
            (None, Kind::Secret(..)) if !self.config.token.is_empty() => {
                "↑↓ move · enter edit · x sign out · esc close"
            }
            (None, Kind::Text(..) | Kind::List(_) | Kind::Secret(..)) => {
                "↑↓ move · enter edit · esc close"
            }
            (None, Kind::Switch(_)) => "↑↓ move · enter switch · esc close",
            (None, Kind::Choice(..)) => "↑↓ move · ←→ change · esc close",
            (None, Kind::Sync) => "↑↓ move · enter turn on · x turn off · esc close",
        };
        let (note, style) = match &self.note {
            Some((note, style)) => (one_line(note), *style),
            None => (field.help.to_string(), theme::DIM),
        };
        Panel {
            head: Vec::new(),
            lines,
            focus,
            cursor,
            foot: vec![
                Line::styled(format!(" {note}"), style),
                Line::styled(
                    format!(" {keys} · {}", one_line(&self.path.display().to_string())),
                    theme::DIM,
                ),
            ],
        }
    }
}

fn overridden(field: &Field) -> Option<&'static str> {
    field
        .env
        .filter(|name| std::env::var_os(name).is_some_and(|value| !value.is_empty()))
}

fn value(field: &Field, config: &ClientConfig) -> Vec<Span<'static>> {
    let shown = one_line(&field.shown(config));
    match field.kind {
        Kind::Switch(_) | Kind::Sync if shown == "on" => vec![Span::styled("✔ on", theme::OK)],
        Kind::Switch(_) | Kind::Sync => vec![Span::styled("✗ off", theme::DIM)],
        Kind::Choice(choices, ..) => {
            // All of them, so that nobody has to step through to see them.
            let mut spans = Vec::new();
            if !choices.contains(&shown.as_str()) {
                spans.push(Span::styled(format!("✔ {shown}  "), theme::OK));
            }
            for choice in choices {
                spans.push(if *choice == shown {
                    Span::styled(format!("✔ {choice}  "), theme::OK)
                } else {
                    Span::styled(format!("{choice}  "), theme::DIM)
                });
            }
            spans
        }
        _ if shown.is_empty() => vec![Span::styled("(empty)", theme::DIM)],
        _ => vec![Span::raw(shown)],
    }
}

/// The part of a long line around the cursor, and the cursor's column in it.
fn window(editor: &mut Editor, secret: bool, room: u16) -> (String, u16) {
    if secret {
        // Only its length is visible, with the cursor always at the end.
        let count = editor.text().graphemes(true).count();
        let dots = count.min(usize::from(room.saturating_sub(1)));
        return ("•".repeat(dots), u16::try_from(dots).unwrap_or(u16::MAX));
    }
    let (text, column) = editor.window(room);
    (text.to_string(), column)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_key_is_never_shown_in_full() {
        assert_eq!(masked("sub_k_0123456789"), "sub_k_01••••••");
        assert_eq!(masked("short"), "s••••••");
        assert_eq!(masked(""), "(not set)");
    }

    #[test]
    fn the_cursor_of_a_long_value_stays_visible() {
        let mut editor = Editor::default();
        editor.insert("/very/long/path/你好");
        let (text, column) = window(&mut editor, false, 8);
        assert!(column < 8, "{column}");
        assert!(text.ends_with("你好"), "{text}");
        editor.home();
        let (text, column) = window(&mut editor, false, 8);
        assert_eq!((text.as_str(), column), ("/very/lo", 0));
    }

    #[test]
    fn a_very_long_field_scrolls_to_the_true_cursor() {
        let mut editor = Editor::default();
        editor.set_text(&format!("{}ending", "z".repeat(65535)));
        let (text, col) = window(&mut editor, false, 10);
        assert!(text.ends_with("ending"), "{text}");
        assert_eq!(col, 9);
    }
}
