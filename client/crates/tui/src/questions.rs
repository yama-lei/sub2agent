//! Questions with ready answers, asked one after the other.

use std::collections::BTreeMap;
use std::ops::Range;

use acp_client::{PendingRequestId, schema as acp};
use crossterm::event::{KeyCode, KeyEvent, KeyModifiers};
use ratatui::style::Style;
use ratatui::text::{Line, Span};
use sub_core::{announces, is_own_words, own_words, place};

use crate::choices::one_line;
use crate::dialog::Panel;
use crate::editor::{Editor, columns};
use crate::{blocks, composer, theme};

/// How agents mark the answer they would pick.
const RECOMMENDED: &str = "(Recommended)";
/// The entry for an answer in the user's own words, while it is empty.
const OWN_WORDS: &str = "Type something else…";
/// Rows of a preview under the answers; Ctrl+O shows all of it.
const PREVIEW_ROWS: usize = 12;

#[derive(Debug)]
pub struct Questions {
    pub id: PendingRequestId,
    message: String,
    all: Vec<Question>,
    /// The question on the screen; after the last one, what was answered.
    step: usize,
    /// The entry with the focus.
    at: usize,
    /// The preview is in the part that scrolls.
    unfolded: bool,
    /// Rows of the panel with each entry, and the entries in full view.
    rows: Vec<Range<usize>>,
    visible: Range<usize>,
}

#[derive(Debug)]
struct Question {
    name: String,
    /// The field for an answer in the user's own words.
    own: Option<String>,
    /// A short name, if the agent gave one besides the question.
    header: Option<String>,
    text: String,
    required: bool,
    many: Option<Range<u64>>,
    options: Vec<Answer>,
    typed: Editor,
    error: Option<String>,
}

#[derive(Debug)]
struct Answer {
    value: String,
    label: String,
    about: Option<String>,
    preview: Option<String>,
    chosen: bool,
}

/// What can be picked on one screen, in this order.
#[derive(Debug, Clone, Copy, PartialEq)]
enum Entry {
    Option(usize),
    Own,
    Next,
    Skip,
}

impl Questions {
    /// `None` when the form is anything but questions with ready answers.
    pub fn new(
        id: PendingRequestId,
        message: &str,
        schema: &acp::ElicitationSchema,
    ) -> Option<Self> {
        let fields = &schema.properties;
        let required = schema.required.as_deref().unwrap_or_default();
        let mut names: Vec<&String> = fields
            .keys()
            .filter(|name| !is_own_words(name, fields))
            .collect();
        names.sort_by_key(|name| place(name));
        let single = names.len() == 1;
        let mut all = Vec::new();
        for name in names {
            let own = own_words(name, fields);
            if let Some(own) = &own {
                let text = matches!(
                    fields.get(own),
                    Some(acp::ElicitationPropertySchema::String(_))
                );
                // Either field may stay empty, or it is another kind of form.
                let other = own.ends_with("_other");
                if !text || other && (required.contains(own) || required.contains(name)) {
                    return None;
                }
            }
            let mut question = Question::new(name, own, fields.get(name)?)?;
            question.required = required.contains(name);
            if single && !announces(message) {
                question.text = message.to_string();
            }
            all.push(question);
        }
        if all.is_empty() {
            return None;
        }
        let mut questions = Self {
            id,
            message: if single || announces(message) {
                String::new()
            } else {
                message.to_string()
            },
            all,
            step: 0,
            at: 0,
            unfolded: false,
            rows: Vec::new(),
            visible: 0..0,
        };
        questions.go(0);
        Some(questions)
    }

    fn entries(&self) -> Vec<Entry> {
        let several = self.all.len() > 1;
        let Some(question) = self.all.get(self.step) else {
            return vec![Entry::Next, Entry::Skip];
        };
        let mut entries: Vec<_> = (0..question.options.len()).map(Entry::Option).collect();
        if question.own.is_some() {
            entries.push(Entry::Own);
        }
        if question.many.is_some() {
            entries.push(Entry::Next);
        }
        if !several {
            entries.push(Entry::Skip);
        }
        entries
    }

    fn current(&self) -> Option<Entry> {
        self.entries().get(self.at).copied()
    }

    fn go(&mut self, step: usize) {
        self.step = step;
        self.unfolded = false;
        // At the answer that was given, or else at the first.
        self.at = self.all.get(step).map_or(0, |question| {
            let typed = !question.typed.text().trim().is_empty();
            let chosen = question.options.iter().position(|option| option.chosen);
            match chosen {
                Some(chosen) => chosen,
                None if typed => question.options.len(),
                None => 0,
            }
        });
    }

    /// To the next or the previous question; the review is one of the stops.
    fn turn(&mut self, forward: bool) {
        let stops = self.last() + 1;
        if stops > 1 {
            let by = if forward { 1 } else { stops - 1 };
            self.go((self.step + by) % stops);
        }
    }

    fn last(&self) -> usize {
        // A single question needs no overview.
        if self.all.len() > 1 {
            self.all.len()
        } else {
            0
        }
    }

    pub fn paste(&mut self, text: &str) {
        self.write(&one_line(text));
    }

    /// Adds to the answer in the user's own words, if there can be one.
    fn write(&mut self, text: &str) {
        let own = self.entries().iter().position(|e| *e == Entry::Own);
        if let Some(own) = own
            && let Some(question) = self.all.get_mut(self.step)
        {
            self.at = own;
            question.typed.insert(text);
            question.error = None;
        }
    }

    pub fn key(&mut self, key: &KeyEvent) -> Option<acp::ElicitationAction> {
        let count = self.entries().len();
        let typing = self.current() == Some(Entry::Own);
        let plain = key.modifiers.is_empty();
        match key.code {
            KeyCode::Char('o') if key.modifiers == KeyModifiers::CONTROL => {
                self.unfolded = !self.unfolded;
            }
            KeyCode::Down => self.at = (self.at + 1) % count,
            KeyCode::Up => self.at = (self.at + count - 1) % count,
            KeyCode::Tab => self.turn(true),
            KeyCode::BackTab => self.turn(false),
            KeyCode::Enter if plain => return self.pick(self.at, false),
            _ if typing => {
                // The answer is one line; Ctrl+J and friends do nothing.
                if !composer::is_newline(key)
                    && let Some(question) = self.all.get_mut(self.step)
                {
                    composer::edit(&mut question.typed, key);
                    question.error = None;
                }
            }
            KeyCode::Right if self.step < self.last() => self.go(self.step + 1),
            KeyCode::Left if self.step > 0 => self.go(self.step - 1),
            KeyCode::Char(' ') if plain => {
                if matches!(self.current(), Some(Entry::Option(_))) {
                    return self.pick(self.at, false);
                }
            }
            KeyCode::Char(c @ '1'..='9') if plain => return self.click(c),
            // Typing words is an answer in one's own words.
            KeyCode::Char(c)
                if !c.is_whitespace() && (key.modifiers - KeyModifiers::SHIFT).is_empty() =>
            {
                self.write(&c.to_string());
            }
            _ => {}
        }
        None
    }

    /// Picks the entry with this number.
    pub fn click(&mut self, digit: char) -> Option<acp::ElicitationAction> {
        let index = usize::try_from(digit.to_digit(10)?).ok()?.checked_sub(1)?;
        self.visible
            .contains(&index)
            .then(|| self.pick(index, true))?
    }

    /// `direct` when it was not selected before.
    fn pick(&mut self, index: usize, direct: bool) -> Option<acp::ElicitationAction> {
        let entry = *self.entries().get(index)?;
        if !self.visible.contains(&index) {
            return None;
        }
        self.at = index;
        let last = self.last();
        let Some(question) = self.all.get_mut(self.step) else {
            return match entry {
                Entry::Skip => Some(acp::ElicitationAction::Decline),
                _ => self.submit(),
            };
        };
        question.error = None;
        match entry {
            Entry::Skip => return Some(acp::ElicitationAction::Decline),
            Entry::Option(option) if question.many.is_some() => {
                let option = question.options.get_mut(option)?;
                option.chosen = !option.chosen;
                return None;
            }
            Entry::Option(option) => {
                question.typed.take();
                for (at, other) in question.options.iter_mut().enumerate() {
                    other.chosen = at == option;
                }
            }
            Entry::Own if direct || question.typed.text().trim().is_empty() => return None,
            Entry::Own if question.many.is_some() => {
                self.at = index + 1;
                return None;
            }
            Entry::Own => {
                for option in &mut question.options {
                    option.chosen = false;
                }
            }
            Entry::Next => {
                question.error = question.wrong(last == 0);
                if question.error.is_some() {
                    return None;
                }
            }
        }
        if last == 0 {
            return self.submit();
        }
        self.go(self.step + 1);
        None
    }

    fn submit(&mut self) -> Option<acp::ElicitationAction> {
        let mut content = BTreeMap::new();
        for index in 0..self.all.len() {
            let question = &mut self.all[index];
            question.error = question.wrong(false);
            if question.error.is_some() {
                self.go(index);
                return None;
            }
            question.answer(&mut content);
        }
        Some(acp::ElicitationAction::Accept(
            acp::ElicitationAcceptAction::new().content(content),
        ))
    }

    pub fn panel(&mut self, width: u16, muted: bool) -> Panel {
        let mut panel = Panel::default();
        if !self.message.trim().is_empty() {
            let message = sub_render::plain(&self.message, width);
            panel.detail.extend(blocks::styled(message, theme::DIM));
        }
        if self.last() > 0 {
            panel.detail.push(self.steps(width));
        }
        self.rows.clear();
        self.visible = 0..0;
        let entries = self.entries();
        let several = self.last() > 0;
        let at = self.at;
        let Some(question) = self.all.get_mut(self.step) else {
            panel.detail.push(Line::default());
            for question in &self.all {
                panel.detail.extend(question.review(width));
            }
            panel.answers.push(Line::default());
            for (index, label) in ["Submit these answers", "Skip all the questions"]
                .into_iter()
                .enumerate()
            {
                let focused = at == index;
                let start = panel.answers.len();
                panel
                    .answers
                    .extend(entry(index, None, label, focused, muted, width));
                self.rows.push(start..panel.answers.len());
            }
            panel.focus = self.rows.get(at).map(|rows| rows.end - 1);
            panel.help = help(&["↑/↓ to choose", "enter to confirm"], true, width);
            return panel;
        };
        if !panel.detail.is_empty() {
            panel.detail.push(Line::default());
        }
        let text = sub_render::plain(&question.text, width.saturating_sub(2).max(1));
        panel.detail.extend(blocks::hang(
            blocks::styled(text, theme::BOLD),
            Span::styled("? ", theme::WARN),
            "  ",
        ));
        let many = question.many.is_some();
        let rows = &mut panel.answers;
        rows.push(Line::default());
        for (index, kind) in entries.iter().enumerate() {
            let focused = at == index;
            let start = rows.len();
            match *kind {
                Entry::Option(option) => {
                    let option = &question.options[option];
                    let mark = mark(many, option.chosen);
                    rows.extend(entry(index, mark, &option.label, focused, muted, width));
                    if let Some(about) = &option.about {
                        let indent = if many { "       " } else { "     " };
                        let room = width.saturating_sub(columns(indent)).max(1);
                        let about = sub_render::plain(&one_line(about), room);
                        rows.extend(blocks::hang(
                            blocks::styled(about, theme::DIM),
                            Span::raw(indent),
                            indent,
                        ));
                    }
                }
                Entry::Own if focused || !question.typed.is_empty() => {
                    let chosen = !question.typed.text().trim().is_empty();
                    let lead = lead(index, mark(many, chosen), focused);
                    let indent = columns(&lead);
                    let field = width.saturating_sub(indent).max(2);
                    let (row, column) = question.typed.cursor(field);
                    if focused {
                        panel.cursor = Some((start + row, column + indent));
                    }
                    let spans = question.typed.rows(field).to_vec();
                    for (part, range) in spans.into_iter().enumerate() {
                        let lead = if part == 0 {
                            lead.clone()
                        } else {
                            " ".repeat(usize::from(indent))
                        };
                        let mut text = question.typed.text()[range].to_string();
                        let lead_style = style(focused, muted);
                        let mut style = lead_style;
                        if question.typed.is_empty() {
                            text = crate::view::cut(OWN_WORDS, field);
                            style = theme::DIM;
                        }
                        rows.push(Line::from(vec![
                            Span::styled(lead, lead_style),
                            Span::styled(text, style),
                        ]));
                    }
                }
                Entry::Own => {
                    rows.extend(entry(
                        index,
                        mark(many, false),
                        OWN_WORDS,
                        false,
                        muted,
                        width,
                    ));
                }
                Entry::Next => {
                    let label = if several { "Next" } else { "Submit" };
                    rows.extend(entry(index, None, label, focused, muted, width));
                }
                Entry::Skip => rows.extend(entry(
                    index,
                    None,
                    "Skip the question",
                    focused,
                    muted,
                    width,
                )),
            }
            self.rows.push(start..rows.len());
            if focused {
                panel.focus = Some(rows.len() - 1);
            }
        }
        if let Some(error) = &question.error {
            rows.extend(blocks::styled(
                sub_render::plain(error, width),
                theme::ERROR,
            ));
        }
        let previews = question.previews(width);
        if !previews.is_empty() {
            let shown = match entries.get(at) {
                Some(Entry::Option(option)) => previews.get(*option).cloned().unwrap_or_default(),
                _ => Vec::new(),
            };
            if self.unfolded {
                panel.detail.extend(shown);
            } else {
                // As tall as the tallest, or the screen jumps with each key.
                let tallest = previews.iter().map(Vec::len).max().unwrap_or(0);
                let height = tallest.min(PREVIEW_ROWS);
                let hidden = shown.len().saturating_sub(height);
                let mut shown = shown;
                if hidden > 0 {
                    shown.truncate(height - 1);
                    shown.push(blocks::more(hidden + 1, width));
                }
                shown.resize(height, Line::default());
                rows.push(Line::default());
                rows.extend(shown);
            }
        }
        let keys: &[&str] = match entries.get(at) {
            Some(Entry::Own) => &["type your answer", "enter to confirm"],
            Some(Entry::Option(_)) if many => &["↑/↓ to move", "space to choose"],
            _ => &["↑/↓ to choose", "enter to confirm"],
        };
        panel.help = help(keys, several, width);
        panel
    }

    /// The questions by their short names, with what is done.
    fn steps(&self, width: u16) -> Line<'static> {
        let mut spans = Vec::new();
        let named = self.all.iter().all(|question| question.header.is_some());
        for (index, question) in self.all.iter().enumerate() {
            let (mark, done) = if question.answered() {
                ("✓", theme::OK)
            } else {
                ("○", theme::DIM)
            };
            let style = if index == self.step {
                theme::SELECTED
            } else {
                Style::new()
            };
            spans.push(Span::styled(mark, done));
            spans.push(Span::styled(
                format!(" {}", question.header.as_deref().unwrap_or_default()),
                style,
            ));
            spans.push(Span::raw("   "));
        }
        let review = self.step == self.all.len();
        spans.push(Span::styled(
            "Review",
            if review { theme::SELECTED } else { theme::DIM },
        ));
        let line = Line::from(spans);
        if named && line.width() <= usize::from(width) {
            return line;
        }
        let text = match self.all.get(self.step) {
            Some(question) => {
                let header = question.header.as_deref().unwrap_or_default();
                let (at, count) = (self.step + 1, self.all.len());
                format!("Question {at} of {count}  {header}")
            }
            None => "Review".to_string(),
        };
        Line::styled(crate::view::cut(&text, width), theme::SELECTED)
    }

    /// The panel rows of each entry in view, with the number that picks it.
    pub fn show(&mut self, rows: Range<usize>) -> impl Iterator<Item = (usize, char)> + '_ {
        let first = self.rows.partition_point(|r| r.start < rows.start);
        let end = self.rows.partition_point(|r| r.end <= rows.end);
        self.visible = first..end.max(first);
        self.visible
            .clone()
            .take_while(|index| *index < 9)
            .flat_map(|index| {
                let digit = char::from(b'1' + index as u8);
                self.rows[index].clone().map(move |row| (row, digit))
            })
    }
}

/// What the keys do, in as many words as fit.
fn help(keys: &[&str], several: bool, width: u16) -> String {
    let join = |questions: &str| {
        let mut parts = keys.to_vec();
        if several {
            parts.push(questions);
        }
        parts.push("esc to cancel");
        parts.join(" · ")
    };
    let long = join("tab/shift+tab for the next/previous question");
    if columns(&long) <= width {
        return long;
    }
    let short = join("tab next question");
    if columns(&short) <= width {
        return short;
    }
    // Moving around first: that is what cannot be guessed.
    let questions = if several { "tab next · " } else { "" };
    let brief = |keys: &[&str]| {
        let keys = keys.join(" · ").replace(" to ", " ");
        format!("{questions}{keys} · esc cancel")
    };
    crate::dialog::fitting(
        width,
        &[
            &brief(keys),
            &brief(&keys[..1]),
            &format!("{questions}esc cancel"),
            "esc cancel",
        ],
    )
}

fn style(focused: bool, muted: bool) -> Style {
    if muted {
        theme::DIM
    } else if focused {
        theme::SELECTED
    } else {
        Style::new()
    }
}

fn mark(many: bool, chosen: bool) -> Option<&'static str> {
    match (many, chosen) {
        (true, true) => Some("☒"),
        (true, false) => Some("☐"),
        (false, true) => Some("✓"),
        (false, false) => None,
    }
}

fn lead(index: usize, mark: Option<&str>, focused: bool) -> String {
    let arrow = if focused { "❯" } else { " " };
    let mark = mark.map_or(String::new(), |mark| format!("{mark} "));
    format!("{arrow} {}. {mark}", index + 1)
}

fn entry(
    index: usize,
    mark: Option<&str>,
    label: &str,
    focused: bool,
    muted: bool,
    width: u16,
) -> Vec<Line<'static>> {
    let lead = lead(index, mark, focused);
    let indent = if mark.is_some() { "       " } else { "     " };
    let room = width.saturating_sub(columns(&lead)).max(1);
    let style = style(focused, muted);
    let mut label = blocks::styled(sub_render::plain(&one_line(label), room), style);
    if let Some(last) = label.last_mut()
        && let Some(text) = last.to_string().strip_suffix(RECOMMENDED)
    {
        let hint = if muted { theme::DIM } else { theme::OK };
        *last = Line::from(vec![
            Span::styled(text.to_string(), style),
            Span::styled(RECOMMENDED, hint),
        ]);
    }
    let lead_style = if focused { style } else { theme::DIM };
    blocks::hang(label, Span::styled(lead, lead_style), indent)
}

/// Some agents put it in front, where it hides what differs.
fn readable(label: &str) -> String {
    match label.strip_prefix(RECOMMENDED).map(str::trim) {
        Some(rest) if !rest.is_empty() => format!("{rest} {RECOMMENDED}"),
        _ => label.to_string(),
    }
}

impl Question {
    fn new(
        name: &str,
        own: Option<String>,
        property: &acp::ElicitationPropertySchema,
    ) -> Option<Self> {
        use acp::ElicitationPropertySchema as Schema;
        let plain = |values: &[String]| {
            let options = values.iter().map(|value| Answer {
                value: value.clone(),
                label: readable(value),
                about: None,
                preview: None,
                chosen: false,
            });
            options.collect::<Vec<_>>()
        };
        let titled = |options: &[acp::EnumOption]| options.iter().map(Answer::new).collect();
        let (title, description, many, mut options, defaults) = match property {
            Schema::String(s) => {
                let options: Vec<_> = match (&s.one_of, &s.enum_values) {
                    (Some(options), _) => titled(options),
                    (None, Some(values)) => plain(values),
                    // A question of the agent itself without ready answers.
                    (None, None)
                        if name.starts_with("question_")
                            && own.is_none()
                            && s.min_length.is_none()
                            && s.max_length.is_none() =>
                    {
                        Vec::new()
                    }
                    (None, None) => return None,
                };
                (
                    &s.title,
                    &s.description,
                    None,
                    options,
                    s.default.clone().into_iter().collect::<Vec<_>>(),
                )
            }
            Schema::Array(s) => {
                let options = match &s.items {
                    acp::MultiSelectItems::String(items) => plain(&items.values),
                    acp::MultiSelectItems::Titled(items) => titled(&items.options),
                    _ => return None,
                };
                let limits = s.min_items.unwrap_or(0)..s.max_items.unwrap_or(u64::MAX);
                (
                    &s.title,
                    &s.description,
                    Some(limits),
                    options,
                    s.default.clone().unwrap_or_default(),
                )
            }
            _ => return None,
        };
        for option in &mut options {
            option.chosen = defaults.contains(&option.value);
        }
        let mut typed = Editor::default();
        let own = if options.is_empty() && many.is_none() {
            typed.insert(&one_line(&defaults.concat()));
            Some(name.to_string())
        } else {
            own
        };
        let header = one_line(title.as_deref().unwrap_or(name));
        Some(Self {
            name: name.to_string(),
            own,
            text: description.clone().unwrap_or_else(|| header.clone()),
            header: description.is_some().then_some(header),
            required: false,
            many,
            options,
            typed,
            error: None,
        })
    }

    fn answered(&self) -> bool {
        self.options.iter().any(|option| option.chosen) || !self.typed.text().trim().is_empty()
    }

    /// Why it cannot be sent like this.
    fn wrong(&self, needed: bool) -> Option<String> {
        if !self.answered() {
            return (needed || self.required).then(|| "Please choose an answer".to_string());
        }
        let limits = self.many.as_ref()?;
        let chosen = self.options.iter().filter(|option| option.chosen).count() as u64;
        // The user's own words stand for as many as they like.
        if chosen < limits.start && self.typed.text().trim().is_empty() {
            Some(format!("Choose at least {}", limits.start))
        } else if chosen > limits.end {
            Some(format!("Choose at most {}", limits.end))
        } else {
            None
        }
    }

    fn answer(&self, content: &mut BTreeMap<String, acp::ElicitationContentValue>) {
        use acp::ElicitationContentValue as Value;
        let chosen = self.options.iter().filter(|option| option.chosen);
        let mut chosen: Vec<String> = chosen.map(|option| option.value.clone()).collect();
        if !chosen.is_empty() {
            let value = if self.many.is_some() {
                Value::StringArray(chosen)
            } else {
                Value::String(chosen.swap_remove(0))
            };
            content.insert(self.name.clone(), value);
        }
        let typed = self.typed.text().trim();
        if let Some(own) = &self.own
            && !typed.is_empty()
        {
            content.insert(own.clone(), Value::String(typed.to_string()));
        }
    }

    fn review(&self, width: u16) -> Vec<Line<'static>> {
        let chosen = self.options.iter().filter(|option| option.chosen);
        let mut parts: Vec<_> = chosen.map(|option| one_line(&option.label)).collect();
        let typed = self.typed.text().trim();
        if !typed.is_empty() {
            parts.push(typed.to_string());
        }
        let answer = (!parts.is_empty()).then(|| parts.join(", "));
        crate::cards::answer(&self.text, answer.as_deref(), width)
    }

    /// One for each option, or none at all.
    fn previews(&self, width: u16) -> Vec<Vec<Line<'static>>> {
        if self.options.iter().all(|option| option.preview.is_none()) {
            return Vec::new();
        }
        let inner = width.saturating_sub(2).max(1);
        let options = self.options.iter().map(|option| match &option.preview {
            Some(preview) => blocks::hang(
                sub_render::plain(preview.trim_end(), inner),
                Span::styled("│ ", theme::RULE),
                "│ ",
            ),
            None => Vec::new(),
        });
        options.collect()
    }
}

impl Answer {
    fn new(option: &acp::EnumOption) -> Self {
        let meta = option.meta.as_ref();
        let preview = meta
            .and_then(|meta| {
                meta.get("_claude/askUserQuestionOption")?
                    .get("preview")?
                    .as_str()
            })
            .filter(|preview| !preview.trim().is_empty());
        Self {
            value: option.value.clone(),
            label: readable(&option.title),
            about: option.description.clone().filter(|text| !text.is_empty()),
            preview: preview.map(str::to_string),
            chosen: false,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use KeyCode::{BackTab, Char, Down, Enter, Left};
    use serde_json::{Value, json};

    fn questions(message: &str, fields: Value) -> Option<Questions> {
        let schema = json!({"type": "object", "properties": fields});
        let schema = serde_json::from_value(schema).expect("schema");
        Questions::new(PendingRequestId(1), message, &schema)
    }

    fn screen(questions: &mut Questions) -> String {
        let panel = questions.panel(60, false);
        let _ = questions.show(0..panel.answers.len()).count();
        let lines = panel.detail.iter().chain(&panel.answers);
        lines.map(|line| format!("{line}\n")).collect()
    }

    #[test]
    fn questions_say_at_any_width_how_to_leave_them() {
        for keys in [
            ["↑/↓ to choose", "enter to confirm"],
            ["type your answer", "enter to confirm"],
        ] {
            for width in 10..120 {
                for several in [false, true] {
                    let help = help(&keys, several, width);
                    assert!(help.contains("esc"), "{width}: {help}");
                    assert!(columns(&help) <= width, "{width}: {help}");
                }
            }
        }
    }

    /// Presses keys as a user does: each one after a look at the screen.
    fn press(questions: &mut Questions, codes: &[KeyCode]) -> Option<acp::ElicitationAction> {
        let mut answer = None;
        for code in codes {
            screen(questions);
            answer = questions.key(&KeyEvent::new(*code, KeyModifiers::NONE));
        }
        answer
    }

    fn sent(answer: Option<acp::ElicitationAction>) -> Value {
        let Some(acp::ElicitationAction::Accept(accept)) = answer else {
            panic!("not accepted: {answer:?}");
        };
        json!(accept.content)
    }

    fn depth() -> Value {
        json!({
            "question_0": {"type": "string", "title": "Depth", "oneOf": [
                {"const": "3", "title": "Three", "description": "As it is"},
                {"const": "4", "title": "Four"}]},
            "question_0_custom": {"type": "string", "title": "Other"}
        })
    }

    #[test]
    fn one_question_is_answered_with_one_key() {
        let mut asked = questions("How deep?", depth()).expect("questions");
        let text = screen(&mut asked);
        for part in [
            "How deep?",
            "1. Three\n     As it is",
            "3. Type something else",
        ] {
            assert!(text.contains(part), "{part}: {text}");
        }
        assert!(text.contains("❯ 1. Three"), "{text}");
        assert_eq!(
            sent(press(&mut asked, &[Enter])),
            json!({"question_0": "3"})
        );
        assert_eq!(
            sent(press(&mut asked, &[Char('2')])),
            json!({"question_0": "4"})
        );
        let skipped = press(&mut asked, &[Char('4')]);
        assert_eq!(skipped, Some(acp::ElicitationAction::Decline));
    }

    #[test]
    fn own_words_replace_a_single_answer() {
        let mut asked = questions("How deep?", depth()).expect("questions");
        assert_eq!(press(&mut asked, &[Char('3'), Enter]), None, "still empty");
        // Digits are text now.
        let answer = press(&mut asked, &[Char('1'), Char('2'), Enter]);
        assert_eq!(sent(answer), json!({"question_0_custom": "12"}));
    }

    #[test]
    fn several_questions_end_with_a_review() {
        let mut fields = depth();
        fields["question_10"] =
            json!({"type": "string", "title": "Name", "description": "Its name?"});
        fields["question_2"] = json!({"type": "array", "title": "Who", "description": "Who lives there?",
            "items": {"anyOf": [{"const": "crab", "title": "Crab"}, {"const": "kelp", "title": "Kelp"}]}});
        fields["question_2_custom"] = json!({"type": "string"});
        let mut asked = questions("Please answer", fields).expect("questions");
        press(&mut asked, &[Char('1')]);
        assert!(screen(&mut asked).contains("Who lives there?"));
        press(
            &mut asked,
            &[Char('1'), Char('2'), Char('3'), Char('x'), Enter, Enter],
        );
        // A question without ready answers takes text at once.
        assert!(screen(&mut asked).contains("Its name?"));
        press(&mut asked, &[Char('9'), Enter]);
        let review = screen(&mut asked);
        for part in ["> Three", "> Crab, Kelp, x", "> 9", "1. Submit"] {
            assert!(review.contains(part), "{part}: {review}");
        }
        // Going back keeps the answers.
        press(&mut asked, &[Left, BackTab]);
        assert!(screen(&mut asked).contains("☒ Crab"));
        press(&mut asked, &[Char('1'), Char('4')]);
        press(&mut asked, &[Enter]);
        assert_eq!(
            sent(press(&mut asked, &[Enter])),
            json!({"question_0": "3", "question_2": ["kelp"], "question_2_custom": "x",
                   "question_10": "9"})
        );
    }

    #[test]
    fn a_preview_shows_for_the_selected_answer() {
        let preview = |text: &str| json!({"_claude/askUserQuestionOption": {"preview": text}});
        let mut asked = questions(
            "Which?",
            json!({"question_0": {"type": "string", "oneOf": [
            {"const": "a", "title": "A", "_meta": preview("one")},
            {"const": "b", "title": "B", "_meta": preview("two\nrows")}]}}),
        )
        .expect("questions");
        let one = screen(&mut asked);
        assert!(one.contains("│ one"), "{one}");
        press(&mut asked, &[Down]);
        let two = screen(&mut asked);
        assert!(two.contains("│ rows") && !two.contains("one"), "{two}");
        assert_eq!(one.lines().count(), two.lines().count());
    }

    /// What `agy acp` sends: the question is the title, the field for own
    /// words ends in `_other`.
    fn agy() -> Value {
        json!({
            "q0": {"type": "string", "title": "Which language?",
                "enum": ["(Recommended) Go", "Rust"]},
            "q0_other": {"type": "string", "title": "Other",
                "description": "Optional free-form answer to: Which language?"},
            "q1": {"type": "array", "title": "Which parts?",
                "items": {"type": "string", "enum": ["Client", "Server"]}},
            "q1_other": {"type": "string", "title": "Other",
                "description": "Optional free-form answer to: Which parts?"}
        })
    }

    #[test]
    fn agy_questions_come_one_at_a_time_without_an_other_field() {
        let mut asked = questions("The agent has 2 questions.", agy()).expect("questions");
        let first = screen(&mut asked);
        assert!(first.contains("Question 1 of 2"), "{first}");
        assert!(first.contains("? Which language?"), "{first}");
        assert!(first.contains("1. Go (Recommended)"), "{first}");
        assert!(first.contains("3. Type something else"), "{first}");
        for noise in ["Which parts?", "Optional free-form", "The agent has"] {
            assert!(!first.contains(noise), "{noise}: {first}");
        }
        press(&mut asked, &[Char('1'), Char('2')]);
        // Letters go into the answer in one's own words.
        press(&mut asked, &[Char('D'), Char('B'), Enter, Enter]);
        let review = screen(&mut asked);
        assert!(review.contains("? Which parts?\n> Server, DB"), "{review}");
        assert_eq!(
            sent(press(&mut asked, &[Char('1')])),
            json!({"q0": "(Recommended) Go", "q1": ["Server"], "q1_other": "DB"})
        );
    }

    #[test]
    fn one_agy_question_shows_the_question_and_not_its_announcement() {
        let mut fields = agy();
        let map = fields.as_object_mut().expect("fields");
        map.retain(|name, _| name.starts_with("q0"));
        let mut asked = questions("The agent has a question.", fields).expect("questions");
        let text = screen(&mut asked);
        assert!(text.starts_with("? Which language?\n"), "{text}");
        let answer = press(&mut asked, &[Char('潮'), Char('1'), Enter]);
        assert_eq!(sent(answer), json!({"q0_other": "潮1"}));
    }

    #[test]
    fn any_other_form_is_not_a_list_of_questions() {
        for fields in [
            json!({}),
            json!({"name": {"type": "string"}}),
            json!({"question_0": {"type": "string", "maxLength": 3}}),
            json!({"a": {"type": "string", "enum": ["x"]}, "b": {"type": "boolean"}}),
            json!({"a": {"type": "string"}, "a_other": {"type": "string"}}),
            json!({"a": {"type": "string", "enum": ["x"]}, "a_other": {"type": "boolean"}}),
        ] {
            assert!(questions("?", fields.clone()).is_none(), "{fields}");
        }
    }
}
