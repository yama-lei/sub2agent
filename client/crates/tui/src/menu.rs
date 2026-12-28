//! The list above the composer: commands after `/`, and the values of a
//! setting after `/model ` and the like. It follows from the text alone.

use acp_client::schema as acp;
use sub_core::Session;

use crate::choices::one_line;
use crate::commands::{Known, OWN, Run};
use crate::modes::{Modes, Source, values};

/// A session setting that is changed with a command of its own.
#[derive(Debug, Clone, PartialEq)]
struct Setting {
    command: String,
    about: String,
    source: Source,
    is_mode: bool,
    current: String,
    values: Vec<Value>,
}

#[derive(Debug, Clone, PartialEq)]
struct Value {
    id: String,
    name: String,
    about: Option<String>,
}

/// A new value for a setting.
#[derive(Debug, Clone, PartialEq)]
pub struct Change {
    pub command: String,
    pub source: Source,
    pub is_mode: bool,
    pub value: String,
    /// The value's name, for people.
    pub name: String,
}

#[derive(Debug, Clone, PartialEq)]
pub enum Pick {
    Command {
        name: String,
        then: Then,
    },
    Change(Change),
    /// Text in place of the word at the cursor; Tab puts `drill` instead,
    /// to go on into a folder.
    Insert {
        range: std::ops::Range<usize>,
        text: String,
        drill: Option<String>,
    },
}

/// No entry is selected: Enter sends the text, arrows choose one.
pub const NONE: usize = usize::MAX;

/// What follows a command's name.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Then {
    Nothing,
    /// Text that the agent may or may not require.
    Input,
    /// One of a setting's values.
    Value,
}

/// Texts come from the agent: clean them before drawing.
#[derive(Debug, Clone, PartialEq)]
pub struct Entry {
    pub label: String,
    pub about: String,
    pub current: bool,
    pub pick: Pick,
}

/// What the user did to the list for one text; another text starts afresh.
#[derive(Debug, Default)]
pub struct Menu {
    text: String,
    selected: Option<String>,
    closed: bool,
    pub scroll: usize,
}

impl Menu {
    fn sync(&mut self, text: &str) {
        if self.text != text {
            *self = Self {
                text: text.to_string(),
                ..Self::default()
            };
        }
    }

    /// The entries for `text` and the selected one, if there are any.
    pub fn open(&mut self, known: Known<'_>, text: &str) -> Option<(Vec<Entry>, usize)> {
        self.sync(text);
        if self.closed {
            return None;
        }
        let entries = entries(known, text);
        let chosen = self
            .selected
            .as_ref()
            .and_then(|label| entries.iter().position(|entry| entry.label == *label));
        // Without a filter the list starts at the value in use.
        let start = || {
            text.ends_with(' ')
                .then(|| entries.iter().position(|entry| entry.current))
                .flatten()
        };
        let at = chosen.or_else(start).unwrap_or(0);
        (!entries.is_empty()).then_some((entries, at))
    }

    /// Like `open`, for entries found elsewhere; selected is the one chosen
    /// before, or else `start`.
    pub fn follow(
        &mut self,
        text: &str,
        entries: Vec<Entry>,
        start: usize,
    ) -> Option<(Vec<Entry>, usize)> {
        self.sync(text);
        if self.closed || entries.is_empty() {
            return None;
        }
        let chosen = self
            .selected
            .as_ref()
            .and_then(|label| entries.iter().position(|entry| entry.label == *label));
        Some((entries, chosen.unwrap_or(start)))
    }

    pub fn select(&mut self, entry: &Entry) {
        self.selected = Some(entry.label.clone());
    }

    pub fn close(&mut self) {
        self.closed = true;
    }
}

/// What a text sent with Enter means to the interface itself.
#[derive(Debug, PartialEq)]
pub enum Typed {
    /// Nothing: it is for the agent.
    Text,
    /// A command of this program and what follows its name.
    Own(Run, String),
    /// A setting without a value.
    Incomplete,
    Change(Change),
    /// A value neither we nor the agent know what to do with.
    Unknown {
        command: String,
    },
}

pub fn typed(known: Known<'_>, text: &str) -> Typed {
    let Some((name, value)) = command(text.trim()) else {
        return Typed::Text;
    };
    if let Some(own) = known.find(name)
        && (value.is_none() || own.input.is_some())
    {
        return Typed::Own(own.run, value.unwrap_or("").trim().to_string());
    }
    let Some(session) = known.session else {
        return Typed::Text;
    };
    let settings = settings(session);
    let Some(setting) = named(known, &settings, name) else {
        return Typed::Text;
    };
    let value = value.unwrap_or("").trim();
    if value.is_empty() {
        return Typed::Incomplete;
    }
    let found = setting.values.iter().find(|v| v.id == value).or_else(|| {
        setting
            .values
            .iter()
            .find(|v| rank(&v.name, value) == Some(0))
    });
    match found {
        Some(value) => Typed::Change(setting.change(value)),
        // The agent may accept more than it lists, such as full model names.
        None if known.offers(name) => Typed::Text,
        None => Typed::Unknown {
            command: setting.command.clone(),
        },
    }
}

/// How many bytes of `text` name a known command, and what to show after it
/// while its input is still missing.
pub fn highlight(known: Known<'_>, text: &str) -> Option<(usize, Option<String>)> {
    let (name, rest) = command(text)?;
    let own = known.find(name);
    let settings = known.session.map(settings).unwrap_or_default();
    let setting = named(known, &settings, name).is_some();
    let offered = known
        .session
        .and_then(|s| s.commands().iter().find(|c| c.name == name));
    if !setting && offered.is_none() && own.is_none() {
        return None;
    }
    let hint = match offered.and_then(|command| command.input.as_ref()) {
        _ if own.is_some() => own.and_then(|own| own.input).map(str::to_string),
        Some(acp::AvailableCommandInput::Unstructured(input)) => Some(input.hint.clone()),
        _ => setting.then(|| format!("[{name}]")),
    };
    Some((name.len() + 1, hint.filter(|_| rest == Some(""))))
}

/// What opencode calls the settings, found when typed in full.
fn aliases(command: &str) -> &'static [&'static str] {
    match command {
        "model" => &["models"],
        "effort" => &["variants"],
        "mode" => &["agents"],
        _ => &[],
    }
}

/// The setting behind a typed name, also by an alias that the agent does not
/// use itself.
fn named<'a>(known: Known<'_>, settings: &'a [Setting], name: &str) -> Option<&'a Setting> {
    settings.iter().find(|s| s.command == name).or_else(|| {
        settings
            .iter()
            .find(|s| aliases(&s.command).contains(&name) && !known.offers(name))
    })
}

/// Splits `/name rest`; there is no rest before the space.
fn command(text: &str) -> Option<(&str, Option<&str>)> {
    let text = text.strip_prefix('/')?;
    if text.contains('\n') {
        return None;
    }
    Some(match text.split_once(' ') {
        Some((name, rest)) => (name, Some(rest)),
        None => (text, None),
    })
}

fn offers(session: &Session, name: &str) -> bool {
    Known {
        session: Some(session),
        ..Known::default()
    }
    .offers(name)
}

fn entries(known: Known<'_>, text: &str) -> Vec<Entry> {
    let Some((name, rest)) = command(text) else {
        return Vec::new();
    };
    let settings = known.session.map(settings).unwrap_or_default();
    let mut ranked: Vec<(usize, Entry)> = match rest {
        None => commands(known, &settings)
            .into_iter()
            .filter_map(|entry| {
                let own = &entry.label[1..];
                let aliases = OWN
                    .iter()
                    .find(|o| o.name == own)
                    .map_or_else(|| aliases(own), |o| o.aliases);
                let ranks = std::iter::once(&own).chain(aliases).map(|n| rank(n, name));
                Some((ranks.flatten().min()?, entry))
            })
            .collect(),
        Some(filter) => {
            let Some(setting) = named(known, &settings, name) else {
                return Vec::new();
            };
            let filter = filter.trim();
            setting
                .values
                .iter()
                .filter_map(|value| {
                    let ranks = [rank(&value.id, filter), rank(&value.name, filter)];
                    let best = ranks.into_iter().flatten().min()?;
                    Some((best, setting.entry(value)))
                })
                .collect()
        }
    };
    ranked.sort_by_key(|(rank, _)| *rank);
    ranked.into_iter().map(|(_, entry)| entry).collect()
}

/// How well `text` fits what was typed; the lowest is the best.
fn rank(text: &str, typed: &str) -> Option<usize> {
    let (text, typed) = (text.to_lowercase(), typed.to_lowercase());
    if typed.is_empty() || text == typed {
        return Some(0);
    }
    let at = text.find(&typed)?;
    if at == 0 {
        return Some(1);
    }
    let word = text
        .match_indices(&typed)
        .any(|(at, _)| text[..at].ends_with([':', '-', '_', ' ', '.', '/']));
    Some(if word { 2 } else { 3 })
}

fn commands(known: Known<'_>, settings: &[Setting]) -> Vec<Entry> {
    let entry = |name: &str, about: String, then| Entry {
        label: format!("/{name}"),
        about,
        current: false,
        pick: Pick::Command {
            name: name.to_string(),
            then,
        },
    };
    let mut all: Vec<_> = settings
        .iter()
        .map(|setting| entry(&setting.command, setting.about.clone(), Then::Value))
        .collect();
    let own = |first: bool| {
        known
            .own()
            .filter(move |own| own.first == first)
            .map(|own| {
                let then = own.input.map_or(Then::Nothing, |_| Then::Input);
                entry(own.name, own.about.to_string(), then)
            })
    };
    all.extend(own(true));
    let last: Vec<_> = own(false).collect();
    for command in known.session.map(Session::commands).unwrap_or_default() {
        let new = entry(
            &command.name,
            command.description.clone(),
            if command.input.is_some() {
                Then::Input
            } else {
                Then::Nothing
            },
        );
        let taken = all.iter().chain(&last).any(|e| e.label == new.label);
        if !taken && is_word(&command.name) {
            all.push(new);
        }
    }
    all.extend(last);
    all
}

/// Whether a name can be typed, and looks like what it is.
fn is_word(name: &str) -> bool {
    !name.is_empty() && !name.contains(char::is_whitespace) && one_line(name) == name
}

fn settings(session: &Session) -> Vec<Setting> {
    use acp::SessionConfigOptionCategory as Category;
    let mut found: Vec<Setting> = Vec::new();
    for option in session.config_options() {
        let acp::SessionConfigKind::Select(select) = &option.kind else {
            continue;
        };
        let known = match option.category {
            Some(Category::Model) => Some("model"),
            Some(Category::ThoughtLevel) => Some("effort"),
            // All that changes modes goes through `Modes`.
            Some(Category::Mode) => continue,
            _ => None,
        };
        let id = option.id.to_string();
        let free = |name: &str| found.iter().all(|setting| setting.command != name);
        let command = match known.filter(|name| free(name)) {
            Some(name) => name.to_string(),
            // An agent's own command of that name may mean something else.
            None if free(&id)
                && id != "mode"
                && is_word(&id)
                && !offers(session, &id)
                && OWN.iter().all(|own| own.name != id) =>
            {
                id
            }
            None => continue,
        };
        let values = values(select)
            .into_iter()
            .map(|value| Value {
                id: value.value.to_string(),
                name: value.name.clone(),
                about: value.description.clone(),
            })
            .collect();
        found.push(Setting {
            command,
            about: option
                .description
                .clone()
                .unwrap_or_else(|| option.name.clone()),
            source: Source::Config(option.id.clone()),
            is_mode: false,
            current: select.current_value.to_string(),
            values,
        });
    }
    if let Some(modes) = Modes::of(session) {
        let about = |id: &str| match &modes.source {
            Source::Modes => session
                .modes()
                .iter()
                .find(|mode| mode.id.to_string() == id)
                .and_then(|mode| mode.description.clone()),
            Source::Config(option) => session
                .config_options()
                .iter()
                .find(|o| o.id == *option)
                .and_then(|o| match &o.kind {
                    acp::SessionConfigKind::Select(select) => values(select)
                        .into_iter()
                        .find(|value| value.value.to_string() == id)
                        .and_then(|value| value.description.clone()),
                    _ => None,
                }),
        };
        found.push(Setting {
            command: "mode".to_string(),
            about: "Change the mode".to_string(),
            is_mode: true,
            current: modes.current.clone(),
            values: modes
                .options
                .iter()
                .map(|(id, name)| Value {
                    id: id.clone(),
                    name: name.clone(),
                    about: about(id),
                })
                .collect(),
            source: modes.source,
        });
    }
    found.retain(|setting| !setting.values.is_empty());
    found
}

impl Setting {
    fn change(&self, value: &Value) -> Change {
        Change {
            command: self.command.clone(),
            source: self.source.clone(),
            is_mode: self.is_mode,
            value: value.id.clone(),
            name: value.name.clone(),
        }
    }

    fn entry(&self, value: &Value) -> Entry {
        let letters = |text: &str| -> String {
            text.chars()
                .filter(|c| c.is_alphanumeric())
                .flat_map(char::to_lowercase)
                .collect()
        };
        // "high" needs no "High" beside it.
        let name = (letters(&value.id) != letters(&value.name)).then_some(&value.name);
        let about: Vec<_> = name
            .into_iter()
            .chain(&value.about)
            .filter(|text| !text.trim().is_empty())
            .cloned()
            .collect();
        Entry {
            label: value.id.clone(),
            about: about.join(" · "),
            current: value.id == self.current,
            pick: Pick::Change(self.change(value)),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn select(
        id: &str,
        category: Option<acp::SessionConfigOptionCategory>,
        current: &str,
        values: &[(&str, &str)],
    ) -> acp::SessionConfigOption {
        let values: Vec<_> = values
            .iter()
            .map(|(id, name)| {
                acp::SessionConfigSelectOption::new((*id).to_string(), (*name).to_string())
            })
            .collect();
        let option = acp::SessionConfigOption::select(
            id.to_string(),
            id.to_string(),
            current.to_string(),
            values,
        );
        match category {
            Some(category) => option.category(category),
            None => option,
        }
    }

    fn session(commands: &[&str], options: Vec<acp::SessionConfigOption>) -> Session {
        let mut session = Session::new(acp::SessionId::new("s"));
        let commands = commands
            .iter()
            .map(|name| acp::AvailableCommand::new(*name, "does it"))
            .collect();
        let _ = session.apply(acp_client::AgentEvent::SessionUpdate(
            acp::SessionNotification::new(
                acp::SessionId::new("s"),
                acp::SessionUpdate::AvailableCommandsUpdate(acp::AvailableCommandsUpdate::new(
                    commands,
                )),
            ),
        ));
        session.set_config_options(options);
        session
    }

    fn model() -> acp::SessionConfigOption {
        select(
            "m",
            Some(acp::SessionConfigOptionCategory::Model),
            "opus",
            &[
                ("default", "Opus 5.5"),
                ("opus", "Opus"),
                ("haiku", "Haiku"),
            ],
        )
    }

    fn known(session: &Session) -> Known<'_> {
        Known {
            session: Some(session),
            ..Known::default()
        }
    }

    fn labels(session: &Session, text: &str) -> Vec<String> {
        let entries = entries(known(session), text);
        entries.into_iter().map(|entry| entry.label).collect()
    }

    #[test]
    fn the_best_match_comes_first() {
        let s = session(&["preview", "code-view", "view", "viewer"], vec![]);
        assert_eq!(
            labels(&s, "/view"),
            ["/view", "/viewer", "/code-view", "/preview"]
        );
        assert!(labels(&s, "/usr/bin").is_empty());
        assert!(labels(&s, "/view it").is_empty());
        assert!(labels(&s, "/view\n").is_empty());
        assert!(labels(&s, "view").is_empty());
    }

    #[test]
    fn unprintable_and_repeated_commands_are_left_out() {
        let s = session(
            &["ok", "ok", "two words", "a\u{1b}[31mb", "", "exit"],
            vec![],
        );
        assert_eq!(
            labels(&s, "/"),
            [
                "/settings",
                "/account",
                "/vim",
                "/ok",
                "/clear",
                "/copy",
                "/export",
                "/diff",
                "/context",
                "/status",
                "/theme",
                "/help",
                "/exit"
            ]
        );
    }

    #[test]
    fn the_list_of_values_starts_at_the_current_one() {
        let s = session(&["model"], vec![model()]);
        let mut menu = Menu::default();
        let (entries, at) = menu.open(known(&s), "/model ").expect("entries");
        assert_eq!(entries[at].label, "opus");
        assert_eq!(entries[0].about, "Opus 5.5");
        assert_eq!(entries[1].about, "");
        menu.select(&entries[2]);
        assert_eq!(menu.open(known(&s), "/model ").expect("entries").1, 2);
        menu.close();
        assert!(menu.open(known(&s), "/model ").is_none());
        let (entries, at) = menu.open(known(&s), "/model h").expect("entries");
        assert_eq!(entries[at].label, "haiku");
    }

    #[test]
    fn only_listed_values_are_taken_from_the_agents_own_command() {
        let own = session(&["model"], vec![model()]);
        assert_eq!(typed(known(&own), "/model opusplan"), Typed::Text);
        assert_eq!(typed(known(&own), "/model"), Typed::Incomplete);
        assert!(matches!(
            typed(known(&own), "/model haiku "),
            Typed::Change(change) if change.value == "haiku"
        ));
        let without = session(&[], vec![model()]);
        assert!(matches!(
            typed(known(&without), "/model opusplan"),
            Typed::Unknown { .. }
        ));
    }

    #[test]
    fn settings_are_found_by_the_names_opencode_gives_them() {
        let s = session(&[], vec![model()]);
        assert_eq!(labels(&s, "/models")[0], "/model");
        assert_eq!(labels(&s, "/models "), ["default", "opus", "haiku"]);
        assert_eq!(typed(known(&s), "/models"), Typed::Incomplete);
        assert!(matches!(
            typed(known(&s), "/models haiku"),
            Typed::Change(change) if change.value == "haiku"
        ));
        let own = session(&["models"], vec![model()]);
        assert_eq!(typed(known(&own), "/models haiku"), Typed::Text);
    }

    #[test]
    fn other_options_do_not_hide_a_command_of_the_agent() {
        let values = [("on", "On"), ("off", "Off")];
        let s = session(
            &["fast"],
            vec![
                select("fast", None, "on", &values),
                select("persona", None, "on", &values),
            ],
        );
        assert_eq!(
            labels(&s, "/"),
            [
                "/persona",
                "/settings",
                "/account",
                "/vim",
                "/fast",
                "/clear",
                "/copy",
                "/export",
                "/diff",
                "/context",
                "/status",
                "/theme",
                "/help",
                "/exit"
            ]
        );
        assert_eq!(labels(&s, "/persona "), ["on", "off"]);
        assert!(labels(&s, "/fast ").is_empty());
    }
}
