//! A form the agent asks the user to fill in.

use std::collections::BTreeMap;

use acp_client::{PendingRequestId, schema as acp};
use crossterm::event::{KeyCode, KeyEvent, KeyModifiers};
use ratatui::style::Style;
use ratatui::text::{Line, Span};

use crate::choices::one_line;
use crate::composer;
use crate::dialog::Panel;
use crate::editor::Editor;
use crate::{blocks, theme};

#[derive(Debug)]
pub struct Form {
    pub id: PendingRequestId,
    message: String,
    fields: Vec<Field>,
    /// Index of the field, then "Submit", then "Decline".
    focus: usize,
}

#[derive(Debug)]
struct Field {
    name: String,
    title: String,
    description: Option<String>,
    required: bool,
    input: Input,
    error: Option<String>,
}

#[derive(Debug)]
enum Input {
    Text {
        editor: Editor,
        rule: Rule,
    },
    /// One of several; a yes/no question is one too.
    One {
        options: Vec<(acp::ElicitationContentValue, String)>,
        chosen: Option<usize>,
    },
    Many {
        options: Vec<(String, String)>,
        chosen: Vec<bool>,
        at: usize,
        min: u64,
        max: u64,
    },
}

#[derive(Debug)]
enum Rule {
    Text { min: u32, max: u32 },
    Integer { min: i64, max: i64 },
    Number { min: f64, max: f64 },
}

impl Form {
    /// `None` when the form has a field this client cannot show.
    pub fn new(
        id: PendingRequestId,
        message: &str,
        schema: &acp::ElicitationSchema,
    ) -> Option<Self> {
        let required = schema.required.as_deref().unwrap_or_default();
        let mut fields = schema
            .properties
            .iter()
            .map(|(name, property)| Field::new(name, property, required.contains(name)))
            .collect::<Option<Vec<_>>>()?;
        // The schema has no order; what must be filled in comes first.
        fields.sort_by_key(|field| !field.required);
        Some(Self {
            id,
            message: message.to_string(),
            fields,
            focus: 0,
        })
    }

    pub fn paste(&mut self, text: &str) {
        if let Some(field) = self.fields.get_mut(self.focus)
            && let Input::Text { editor, .. } = &mut field.input
        {
            editor.insert(&one_line(text));
        }
    }

    pub fn key(&mut self, key: &KeyEvent) -> Option<acp::ElicitationAction> {
        let stops = self.fields.len() + 2;
        match key.code {
            KeyCode::Down | KeyCode::Tab => self.focus = (self.focus + 1) % stops,
            KeyCode::Up | KeyCode::BackTab => self.focus = (self.focus + stops - 1) % stops,
            KeyCode::Enter if self.focus < self.fields.len() => self.focus += 1,
            KeyCode::Enter if key.modifiers.is_empty() => {
                return if self.focus == self.fields.len() {
                    self.submit()
                } else {
                    Some(acp::ElicitationAction::Decline)
                };
            }
            _ => {
                if let Some(field) = self.fields.get_mut(self.focus) {
                    field.error = None;
                    field.input.key(key);
                }
            }
        }
        None
    }

    fn submit(&mut self) -> Option<acp::ElicitationAction> {
        let mut content = BTreeMap::new();
        let mut wrong = None;
        for (index, field) in self.fields.iter_mut().enumerate() {
            match field.input.value() {
                Ok(Some(value)) => {
                    content.insert(field.name.clone(), value);
                }
                Ok(None) if field.required => {
                    field.error = Some("Please fill this in".to_string());
                }
                Ok(None) => {}
                Err(error) => field.error = Some(error),
            }
            if field.error.is_some() {
                wrong.get_or_insert(index);
            }
        }
        if let Some(index) = wrong {
            self.focus = index;
            return None;
        }
        Some(acp::ElicitationAction::Accept(
            acp::ElicitationAcceptAction::new().content(content),
        ))
    }

    pub fn panel(&mut self, width: u16) -> Panel {
        let mut panel = Panel {
            detail: vec![Line::styled("The agent asks", theme::SELECTED)],
            help: crate::dialog::fitting(
                width,
                &[
                    "tab or ↑/↓ to move · space or ←/→ to choose · esc to cancel",
                    "↑/↓ move · ←/→ choose · esc cancel",
                    "↑/↓ ←/→ · esc cancel",
                    "esc cancel",
                ],
            ),
            ..Panel::default()
        };
        panel.detail.extend(sub_render::plain(&self.message, width));
        let rows = &mut panel.answers;
        rows.push(Line::default());
        for (index, field) in self.fields.iter_mut().enumerate() {
            let focused = self.focus == index;
            field.lines(width, focused, rows, &mut panel.cursor);
            if focused {
                panel.focus = Some(rows.len() - 1);
            }
        }
        rows.push(Line::default());
        for (index, label) in ["Submit", "Decline"].into_iter().enumerate() {
            let focused = self.focus == self.fields.len() + index;
            if focused {
                panel.focus = Some(rows.len());
            }
            rows.push(Line::styled(
                format!("{} {label}", if focused { "❯" } else { " " }),
                style(focused),
            ));
        }
        panel
    }
}

fn style(focused: bool) -> Style {
    if focused {
        theme::SELECTED
    } else {
        Style::new()
    }
}

impl Field {
    fn new(name: &str, property: &acp::ElicitationPropertySchema, required: bool) -> Option<Self> {
        use acp::ElicitationPropertySchema as Schema;
        let text = |default: Option<String>, rule| {
            let mut editor = Editor::default();
            editor.insert(&one_line(&default.unwrap_or_default()));
            Input::Text { editor, rule }
        };
        let (title, description, input) = match property {
            Schema::String(s) => (&s.title, &s.description, string_input(s, text)),
            Schema::Integer(s) => (
                &s.title,
                &s.description,
                text(
                    s.default.map(|n| n.to_string()),
                    Rule::Integer {
                        min: s.minimum.unwrap_or(i64::MIN),
                        max: s.maximum.unwrap_or(i64::MAX),
                    },
                ),
            ),
            Schema::Number(s) => (
                &s.title,
                &s.description,
                text(
                    s.default.map(|n| n.to_string()),
                    Rule::Number {
                        min: s.minimum.unwrap_or(f64::NEG_INFINITY),
                        max: s.maximum.unwrap_or(f64::INFINITY),
                    },
                ),
            ),
            Schema::Boolean(s) => (
                &s.title,
                &s.description,
                Input::One {
                    options: vec![
                        (acp::ElicitationContentValue::Boolean(true), "Yes".into()),
                        (acp::ElicitationContentValue::Boolean(false), "No".into()),
                    ],
                    chosen: s.default.map(|yes| usize::from(!yes)),
                },
            ),
            Schema::Array(s) => {
                let options: Vec<_> = match &s.items {
                    acp::MultiSelectItems::String(items) => items
                        .values
                        .iter()
                        .map(|v| (v.clone(), v.clone()))
                        .collect(),
                    acp::MultiSelectItems::Titled(items) => titled(&items.options),
                    _ => return None,
                };
                let default = s.default.as_deref().unwrap_or_default();
                let input = Input::Many {
                    chosen: options.iter().map(|(v, _)| default.contains(v)).collect(),
                    options,
                    at: 0,
                    min: s.min_items.unwrap_or(0),
                    max: s.max_items.unwrap_or(u64::MAX),
                };
                (&s.title, &s.description, input)
            }
            _ => return None,
        };
        Some(Self {
            name: name.to_string(),
            title: one_line(title.as_deref().unwrap_or(name)),
            description: description.clone(),
            required,
            input,
            error: None,
        })
    }

    fn lines(
        &mut self,
        width: u16,
        focused: bool,
        rows: &mut Vec<Line<'static>>,
        cursor: &mut Option<(usize, u16)>,
    ) {
        let inner = width.saturating_sub(2).max(1);
        let star = if self.required { " *" } else { "" };
        let title = sub_render::plain(&format!("{}{star}", self.title), inner);
        rows.extend(blocks::hang(
            blocks::styled(title, style(focused)),
            Span::styled(if focused { "❯ " } else { "  " }, style(focused)),
            "  ",
        ));
        let note = |text: &str, style| {
            blocks::hang(
                blocks::styled(sub_render::plain(text, inner), style),
                Span::raw("  "),
                "  ",
            )
        };
        if let Some(description) = &self.description {
            rows.extend(note(description, theme::DIM));
        }
        match &mut self.input {
            Input::Text { editor, .. } => {
                let field = width.saturating_sub(4).max(2);
                let (row, column) = editor.cursor(field);
                if focused {
                    *cursor = Some((rows.len() + row, column + 4));
                }
                let spans = editor.rows(field).to_vec();
                for (index, range) in spans.into_iter().enumerate() {
                    let lead = if index == 0 { "  › " } else { "    " };
                    rows.push(Line::from(vec![
                        Span::styled(lead, theme::DIM),
                        Span::raw(editor.text()[range].to_string()),
                    ]));
                }
            }
            Input::One { options, chosen } => {
                for (index, (_, label)) in options.iter().enumerate() {
                    let on = *chosen == Some(index);
                    let mark = if on { "●" } else { "○" };
                    rows.extend(note(
                        &format!("{mark} {}", one_line(label)),
                        style(on && focused),
                    ));
                }
            }
            Input::Many {
                options,
                chosen,
                at,
                ..
            } => {
                for (index, (_, label)) in options.iter().enumerate() {
                    let mark = if chosen[index] { "☒" } else { "☐" };
                    rows.extend(note(
                        &format!("{mark} {}", one_line(label)),
                        style(focused && *at == index),
                    ));
                }
            }
        }
        if let Some(error) = &self.error {
            rows.extend(note(error, theme::ERROR));
        }
    }
}

fn string_input(
    s: &acp::StringPropertySchema,
    text: impl FnOnce(Option<String>, Rule) -> Input,
) -> Input {
    let options = match (&s.one_of, &s.enum_values) {
        (Some(options), _) => titled(options),
        (None, Some(values)) => values.iter().map(|v| (v.clone(), v.clone())).collect(),
        (None, None) => {
            let rule = Rule::Text {
                min: s.min_length.unwrap_or(0),
                max: s.max_length.unwrap_or(u32::MAX),
            };
            return text(s.default.clone(), rule);
        }
    };
    Input::One {
        chosen: options
            .iter()
            .position(|(value, _)| Some(value) == s.default.as_ref()),
        options: options
            .into_iter()
            .map(|(value, label)| (acp::ElicitationContentValue::String(value), label))
            .collect(),
    }
}

fn titled(options: &[acp::EnumOption]) -> Vec<(String, String)> {
    options
        .iter()
        .map(|option| {
            let label = match &option.description {
                Some(description) => format!("{} — {description}", option.title),
                None => option.title.clone(),
            };
            (option.value.clone(), label)
        })
        .collect()
}

impl Input {
    fn key(&mut self, key: &KeyEvent) {
        let step = match key.code {
            KeyCode::Left => -1,
            KeyCode::Right | KeyCode::Char(' ') => 1,
            _ => 0,
        };
        match self {
            Self::Text { editor, .. } => {
                // A field holds one line; Ctrl+J and friends do nothing.
                if !(key.code == KeyCode::Char('j') && key.modifiers == KeyModifiers::CONTROL) {
                    composer::edit(editor, key);
                }
            }
            Self::One { options, chosen } => *chosen = turn(*chosen, step, options.len()),
            Self::Many {
                chosen,
                at,
                options,
                ..
            } => {
                if key.code == KeyCode::Char(' ') {
                    if let Some(on) = chosen.get_mut(*at) {
                        *on = !*on;
                    }
                } else if let Some(next) = turn(Some(*at), step, options.len()) {
                    *at = next;
                }
            }
        }
    }

    /// The answer; `None` when nothing was entered.
    fn value(&self) -> Result<Option<acp::ElicitationContentValue>, String> {
        match self {
            Self::Text { editor, .. } if editor.is_empty() => Ok(None),
            Self::Text { editor, rule } => rule.check(editor.text()).map(Some),
            Self::One { options, chosen } => Ok(chosen
                .and_then(|index| options.get(index))
                .map(|(value, _)| value.clone())),
            Self::Many {
                options,
                chosen,
                min,
                max,
                ..
            } => {
                let values: Vec<String> = options
                    .iter()
                    .zip(chosen)
                    .filter(|(_, on)| **on)
                    .map(|((value, _), _)| value.clone())
                    .collect();
                let count = values.len() as u64;
                if count == 0 && *min > 0 {
                    Ok(None)
                } else if count < *min {
                    Err(format!("Choose at least {min}"))
                } else if count > *max {
                    Err(format!("Choose at most {max}"))
                } else {
                    Ok(Some(acp::ElicitationContentValue::StringArray(values)))
                }
            }
        }
    }
}

fn turn(at: Option<usize>, step: isize, count: usize) -> Option<usize> {
    if step == 0 || count == 0 {
        return at;
    }
    Some(match at {
        Some(at) => (at + count).saturating_add_signed(step) % count,
        None if step > 0 => 0,
        None => count - 1,
    })
}

impl Rule {
    fn check(&self, text: &str) -> Result<acp::ElicitationContentValue, String> {
        match self {
            Self::Text { min, max } => {
                let count = u32::try_from(text.chars().count()).unwrap_or(u32::MAX);
                if count < *min {
                    Err(format!("Enter at least {min} characters"))
                } else if count > *max {
                    Err(format!("Enter at most {max} characters"))
                } else {
                    Ok(acp::ElicitationContentValue::String(text.to_string()))
                }
            }
            Self::Integer { min, max } => {
                let number: i64 = text
                    .trim()
                    .parse()
                    .map_err(|_| "Enter a whole number".to_string())?;
                range(number, *min, *max, i64::MIN, i64::MAX)?;
                Ok(acp::ElicitationContentValue::Integer(number))
            }
            Self::Number { min, max } => {
                let number: f64 = text
                    .trim()
                    .parse()
                    .ok()
                    .filter(|number: &f64| number.is_finite())
                    .ok_or("Enter a number")?;
                range(number, *min, *max, f64::NEG_INFINITY, f64::INFINITY)?;
                Ok(acp::ElicitationContentValue::Number(number))
            }
        }
    }
}

fn range<T: PartialOrd + std::fmt::Display>(
    number: T,
    min: T,
    max: T,
    lowest: T,
    highest: T,
) -> Result<(), String> {
    if number >= min && number <= max {
        return Ok(());
    }
    Err(if max >= highest {
        format!("Enter {min} or more")
    } else if min <= lowest {
        format!("Enter {max} or less")
    } else {
        format!("Enter a number from {min} to {max}")
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn press(form: &mut Form, codes: &[KeyCode]) -> Option<acp::ElicitationAction> {
        codes
            .iter()
            .filter_map(|code| form.key(&KeyEvent::new(*code, KeyModifiers::NONE)))
            .last()
    }

    #[test]
    fn a_form_says_at_any_width_how_to_leave_it() {
        let schema = acp::ElicitationSchema::new().boolean("agree", false);
        let mut form = Form::new(PendingRequestId(1), "hi", &schema).expect("known fields");
        for width in 10..90 {
            let help = form.panel(width).help;
            assert!(help.contains("esc"), "{width}: {help}");
            assert!(crate::editor::columns(&help) <= width, "{width}: {help}");
        }
    }

    #[test]
    fn a_form_is_checked_before_it_is_sent() {
        let schema = acp::ElicitationSchema::new()
            .integer("age", 1, 9, true)
            .boolean("agree", false);
        let mut form = Form::new(PendingRequestId(1), "hi", &schema).expect("known fields");
        use KeyCode::{Backspace, Char, Down, Enter, Right};
        assert_eq!(press(&mut form, &[Enter, Enter, Enter]), None);
        assert_eq!(form.focus, 0, "the empty required field");
        assert_eq!(press(&mut form, &[Char('0'), Down, Down, Enter]), None);
        assert!(
            form.fields[0]
                .error
                .as_deref()
                .is_some_and(|e| e.contains("1 to 9"))
        );
        let sent = press(&mut form, &[Backspace, Char('7'), Down, Right, Down, Enter]);
        let Some(acp::ElicitationAction::Accept(accept)) = sent else {
            panic!("not accepted: {sent:?}");
        };
        let content = accept.content.expect("content");
        assert_eq!(content["age"], acp::ElicitationContentValue::Integer(7));
        assert_eq!(
            content["agree"],
            acp::ElicitationContentValue::Boolean(true)
        );
    }
}
