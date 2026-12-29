//! A page with a list to choose from, narrowed down by typing.

use crossterm::event::{KeyCode, KeyEvent, KeyModifiers};
use ratatui::style::Style;
use ratatui::text::{Line, Span};

use crate::choices::one_line;
use crate::composer;
use crate::editor::{self, Editor};
use crate::page::{Action, Panel};
use crate::theme;
use crate::view::cut;

pub struct Item {
    /// From the agent in part: cleaned when drawn.
    pub label: String,
    /// At the right, such as a time.
    pub detail: String,
    /// Also found by the filter, but not shown.
    pub hidden: String,
    pub current: bool,
    pub action: Action,
}

pub struct Picker {
    title: String,
    /// What Enter does, for the help line.
    verb: &'static str,
    items: Vec<Item>,
    filter: Editor,
    /// Position among the items that match.
    selected: usize,
    /// Explicit navigation wins over a newly discovered default.
    moved: bool,
    /// Instead of items.
    note: Option<String>,
    error: Option<String>,
    /// What Delete does with an item.
    remove: Option<fn(&Item) -> Option<Action>>,
    /// Delete was pressed once.
    asked: bool,
    chosen: Option<Action>,
}

impl Picker {
    pub fn new(title: impl Into<String>, verb: &'static str, items: Vec<Item>) -> Self {
        let selected = items.iter().position(|item| item.current).unwrap_or(0);
        Self {
            title: title.into(),
            verb,
            items,
            filter: Editor::default(),
            selected,
            moved: false,
            note: None,
            error: None,
            remove: None,
            asked: false,
            chosen: None,
        }
    }

    pub fn note(mut self, text: impl Into<String>) -> Self {
        self.note = Some(text.into());
        self
    }

    pub fn filtered(mut self, text: &str) -> Self {
        self.filter.set_text(text);
        self
    }

    pub fn removing(mut self, remove: fn(&Item) -> Option<Action>) -> Self {
        self.remove = Some(remove);
        self
    }

    /// Fills a list that was still being fetched.
    pub fn fill(&mut self, items: Vec<Item>, empty: &str) {
        self.note = items.is_empty().then(|| empty.to_string());
        self.items = items;
        self.selected = 0;
        self.asked = false;
        self.moved = false;
    }

    /// Preserve the chosen identity as cloud results arrive. A local and a
    /// cloud agent can have the same display name, even in the same list.
    pub fn refill(&mut self, fresh: Picker) {
        let selected = self.matching().get(self.selected).copied();
        let old = std::mem::replace(&mut self.items, fresh.items);
        self.note = fresh.note;
        self.asked = false;
        self.selected = if self.moved || !self.filter.is_empty() {
            selected
                .and_then(|at| {
                    let item = &old[at];
                    self.matching().iter().position(|index| {
                        let candidate = &self.items[*index];
                        if item.hidden.is_empty() {
                            candidate.label == item.label && candidate.detail == item.detail
                        } else {
                            candidate.hidden == item.hidden
                        }
                    })
                })
                .unwrap_or(0)
        } else {
            fresh.selected
        };
    }

    pub fn fail(&mut self, error: String) {
        if self.items.is_empty() {
            self.note = None;
        }
        self.error = Some(error);
    }

    /// Takes out the items that `gone` names.
    pub fn drop_items(&mut self, gone: impl Fn(&Action) -> bool) {
        self.asked = false;
        self.items.retain(|item| !gone(&item.action));
        self.selected = self.selected.min(self.matching().len().saturating_sub(1));
    }

    pub fn take(&mut self) -> Option<Action> {
        self.chosen.take()
    }

    fn matching(&self) -> Vec<usize> {
        let words: Vec<_> = self
            .filter
            .text()
            .split_whitespace()
            .map(str::to_lowercase)
            .collect();
        if words.is_empty() {
            return (0..self.items.len()).collect();
        }
        let fits = |item: &Item| {
            let text = format!("{} {} {}", item.label, item.detail, item.hidden).to_lowercase();
            words.iter().all(|word| text.contains(word))
        };
        (0..self.items.len())
            .filter(|index| fits(&self.items[*index]))
            .collect()
    }

    pub fn step(&mut self, down: bool) {
        let count = self.matching().len();
        if count > 0 {
            self.asked = false;
            self.moved = true;
            self.selected = (self.selected + if down { 1 } else { count - 1 }) % count;
        }
    }

    pub fn key(&mut self, key: &KeyEvent) {
        let ctrl = key.modifiers == KeyModifiers::CONTROL;
        self.error = None;
        match key.code {
            KeyCode::Up => self.step(false),
            KeyCode::Down => self.step(true),
            KeyCode::Char('p') if ctrl => self.step(false),
            KeyCode::Char('n') if ctrl => self.step(true),
            KeyCode::Enter if !self.asked => self.choose(self.selected),
            KeyCode::Delete | KeyCode::Char('x')
                if self.remove.is_some() && (ctrl || key.code == KeyCode::Delete) =>
            {
                self.delete();
            }
            _ => {
                let before = self.filter.text().to_string();
                composer::edit(&mut self.filter, key);
                if self.filter.text() != before {
                    self.selected = 0;
                }
                self.asked = false;
            }
        }
    }

    fn choose(&mut self, at: usize) {
        if let Some(index) = self.matching().get(at) {
            self.chosen = Some(self.items[*index].action.clone());
        }
    }

    fn delete(&mut self) {
        let Some(index) = self.matching().get(self.selected).copied() else {
            return;
        };
        let item = &self.items[index];
        let Some(action) = self.remove.and_then(|remove| remove(item)) else {
            self.error = Some("This one is open and cannot be deleted".to_string());
            return;
        };
        if std::mem::replace(&mut self.asked, true) {
            self.asked = false;
            self.chosen = Some(action);
        }
    }

    pub fn click(&mut self, at: usize) {
        self.asked = false;
        self.selected = at;
        self.choose(at);
    }

    pub fn paste(&mut self, text: &str) {
        self.asked = false;
        self.error = None;
        self.filter.insert(&one_line(text));
        self.selected = 0;
    }

    /// Whether Esc had something to undo here.
    pub fn cancel(&mut self) -> bool {
        if std::mem::take(&mut self.asked) {
            return true;
        }
        if self.filter.is_empty() {
            return false;
        }
        // An index in the filtered list may name a different agent after
        // clearing the filter, especially for a local and cloud namesake.
        self.selected = self.matching().get(self.selected).copied().unwrap_or(0);
        self.moved = true;
        self.error = None;
        self.filter.set_text("");
        true
    }

    /// Keep the choice visible even when a long explanation follows it.
    fn row(item: &Item, selected: bool, width: u16) -> (Line<'static>, Option<String>) {
        let name = one_line(&item.label);
        let mark = if item.current { " ✔" } else { "" };
        let room = width.saturating_sub(4);
        let reserve = editor::columns(&name)
            .saturating_add(editor::columns(mark))
            .min(room.div_ceil(2));
        let full = one_line(&item.detail);
        let detail = cut(&full, room.saturating_sub(reserve + 2));
        // The spare status line can show the rest of the agent or session
        // detail when the right column has room for only the activity.
        let more = (selected && detail != full).then(|| {
            let text = if editor::columns(&full) > width.saturating_sub(2) {
                full.split_once(" · ").map_or(&*full, |(_, rest)| rest)
            } else {
                &full
            };
            cut(text, width.saturating_sub(2))
        });
        let right = editor::columns(&detail);
        let left = if detail.is_empty() {
            room
        } else {
            room.saturating_sub(right + 2)
        };
        let mark = if left > editor::columns(mark) {
            mark
        } else {
            ""
        };
        let label = cut(&name, left.saturating_sub(editor::columns(mark)));
        let gap = room.saturating_sub(editor::columns(&label) + editor::columns(mark) + right);
        let lead = if selected { " ❯ " } else { "   " };
        let label = format!("{lead}{label}{mark}{}", " ".repeat(usize::from(gap)));
        let detail = format!("{detail} ");
        let base = if selected { theme::FOCUS } else { Style::new() };
        let muted = if selected { Style::new() } else { theme::DIM };
        // Colour complements the written activity. No colour carries
        // state by itself, including in monochrome terminals.
        let style = if matches!(item.action, Action::Reopen(_)) {
            match full.split([',', ' ']).next() {
                Some("running" | "starting" | "reconnecting") => theme::ACCENT,
                Some("waiting" | "interrupted") => theme::WARN,
                Some("failed") => theme::ERROR,
                Some("completed") => theme::OK,
                _ => muted,
            }
        } else {
            muted
        };
        let row = Line::from(vec![Span::raw(label), Span::styled(detail, style)]).style(base);
        (row, more)
    }

    pub fn panel(&mut self, width: u16) -> Panel {
        let matching = self.matching();
        let count = match self.items.len() {
            0 => String::new(),
            all => format!("  {} of {all}", matching.len()),
        };
        let title = one_line(&self.title);
        let room = width.saturating_sub(2);
        let count = if editor::columns(&title).saturating_add(editor::columns(&count)) <= room {
            count
        } else {
            String::new()
        };
        let title = cut(&title, room);
        let gap = room.saturating_sub(editor::columns(&title) + editor::columns(&count));
        let mut head = vec![Line::from(vec![
            Span::styled(format!(" {title}"), theme::BOLD),
            Span::styled(
                format!("{}{count}", " ".repeat(usize::from(gap))),
                theme::DIM,
            ),
        ])];
        let mut cursor = None;
        if !self.items.is_empty() {
            let field = if width >= 18 { " search: " } else { " / " };
            let offset = editor::columns(field);
            let (typed, col) = self.filter.window(width.saturating_sub(offset));
            cursor = Some(offset.saturating_add(col));
            head.push(Line::from(vec![
                Span::styled(field, theme::DIM),
                Span::raw(typed.to_string()),
            ]));
        }
        let mut lines = Vec::new();
        let mut extra = None;
        for (at, index) in matching.iter().enumerate() {
            let (row, more) = Self::row(&self.items[*index], at == self.selected, width);
            lines.push((Some(at), row));
            if more.is_some() {
                extra = more;
            }
        }
        if matching.is_empty() && !self.items.is_empty() {
            lines.push((None, Line::styled("   Nothing matches", theme::DIM)));
        }
        if let Some(note) = &self.note {
            let wrapped = sub_render::plain(&one_line(note), width.saturating_sub(4).max(1));
            for line in wrapped {
                let text = crate::transcript::text_of(&line);
                lines.push((None, Line::styled(format!("   {text}"), theme::DIM)));
            }
        }
        let status = if self.asked {
            Line::styled(
                " Delete this for good? Press delete again, or esc to keep it",
                theme::WARN,
            )
        } else if let Some(error) = &self.error {
            Line::styled(format!(" {}", one_line(error)), theme::ERROR)
        } else if let Some(detail) = extra {
            Line::styled(format!(" {detail}"), theme::DIM)
        } else {
            Line::raw("")
        };
        let delete = if self.remove.is_some() {
            " · del delete"
        } else {
            ""
        };
        let full = format!(
            " ↑↓ move · enter {} · type to search{delete} · esc close",
            self.verb
        );
        let help = if self.items.is_empty() {
            " esc close".to_string()
        } else if editor::columns(&full) <= width {
            full
        } else {
            format!(" enter {} · esc close", self.verb)
        };
        Panel {
            head,
            lines,
            focus: (!matching.is_empty()).then_some(self.selected),
            cursor,
            foot: vec![status, Line::styled(help, theme::DIM)],
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::transcript::text_of;

    fn item(name: &str, detail: &str, key: &str) -> Item {
        Item {
            label: name.into(),
            detail: detail.into(),
            hidden: key.into(),
            current: false,
            action: Action::Copy(key.into()),
        }
    }

    #[test]
    fn discovery_does_not_replace_a_selected_local_agent_with_a_cloud_namesake() {
        let local = || item("Codex", "local", "local:codex");
        let other = || item("Other", "local", "local:other");
        let cloud = || item("Codex", "cloud", "codex");
        let mut picker = Picker::new("Agent", "start", vec![other(), local()]);
        picker.step(true);
        picker.refill(Picker::new(
            "Agent",
            "start",
            vec![cloud(), other(), local()],
        ));
        picker.key(&KeyEvent::new(KeyCode::Enter, KeyModifiers::NONE));
        assert_eq!(picker.take(), Some(Action::Copy("local:codex".into())));
    }

    #[test]
    fn a_long_reason_does_not_hide_the_agent_on_narrow_screens() {
        let mut picker = Picker::new(
            "Agent",
            "start",
            vec![item(
                "代码助手",
                "cloud · not allowed for your key",
                "cloud-1",
            )],
        );
        let panel = picker.panel(26);
        let line = &panel.lines[0].1;
        let text = text_of(line);
        assert!(
            text.contains("代码助手") && text.contains("cloud"),
            "{text}"
        );
        assert!(line.width() <= 26);
    }

    #[test]
    fn a_long_detail_from_the_agent_does_not_overflow_the_picker() {
        let mut picker = Picker::new("Copy", "copy", vec![item("text", &"X".repeat(65536), "")]);
        let panel = picker.panel(40);
        let line = &panel.lines[0].1;
        assert!(line.width() <= 40 && text_of(line).contains("text"));
    }

    #[test]
    fn pasting_a_new_filter_does_not_carry_over_delete_confirmation() {
        let mut picker = Picker::new(
            "Resume",
            "resume",
            vec![item("first", "", "1"), item("second", "", "2")],
        )
        .removing(|item| Some(item.action.clone()));
        let delete = KeyEvent::new(KeyCode::Delete, KeyModifiers::NONE);
        picker.key(&delete);
        picker.paste("second");
        picker.key(&delete);
        assert_eq!(picker.take(), None);
    }

    #[test]
    fn clearing_search_keeps_the_same_agent_selected() {
        let mut picker = Picker::new(
            "Agent",
            "start",
            vec![
                item("Code", "cloud", "code"),
                item("Code", "local", "local:code"),
            ],
        );
        picker.paste("local");
        assert!(picker.cancel());
        picker.key(&KeyEvent::new(KeyCode::Enter, KeyModifiers::NONE));
        assert_eq!(picker.take(), Some(Action::Copy("local:code".into())));
    }

    #[test]
    fn an_unmatched_agent_filter_is_reported_even_when_offline() {
        let mut picker = Picker::new("Agent", "start", vec![item("Code", "local", "local:code")])
            .note("No server is set");
        picker.paste("missing");
        let panel = picker.panel(40);
        assert!(
            panel
                .lines
                .iter()
                .any(|(_, row)| text_of(row).contains("Nothing matches"))
        );
        assert!(
            panel
                .lines
                .iter()
                .any(|(_, row)| text_of(row).contains("No server"))
        );
    }

    #[test]
    fn a_narrow_session_row_shows_the_selected_agent_as_well_as_activity() {
        let mut entry = item(
            "Investigate failing tests",
            "waiting, in background · cloud:codex · 2m ago",
            "a",
        );
        entry.action = Action::Reopen(Box::new(acp_client::schema::SessionInfo::new("a", "/repo")));
        let panel = Picker::new("Live work", "join", vec![entry]).panel(34);
        let row = text_of(&panel.lines[0].1);
        assert!(row.contains("waiting"), "{row}");
        assert!(
            row.contains("codex") || text_of(&panel.foot[0]).contains("codex"),
            "{row}"
        );
    }
}
