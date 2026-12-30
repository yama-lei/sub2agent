//! A page of text to read: `/help`, `/status`, `/context` and one file of
//! `/diff`.

use ratatui::text::{Line, Span};

use crate::page::{Action, Panel};
use crate::theme;

/// Draws the text for a width.
pub type Write = Box<dyn Fn(u16) -> Vec<Line<'static>> + Send>;

pub struct Reader {
    title: String,
    write: Write,
    /// A preview can be confirmed only after it reached the screen.
    preview: Option<Preview>,
}

struct Preview {
    destination: String,
    action: Action,
    painted: bool,
    confirmed: bool,
    /// What Tab shows instead, and its name.
    other: Option<(&'static str, Action)>,
    switched: bool,
}

impl Reader {
    pub fn new(title: impl Into<String>, write: Write) -> Self {
        Self {
            title: title.into(),
            write,
            preview: None,
        }
    }

    /// Text that does not depend on the width.
    pub fn fixed(title: impl Into<String>, lines: Vec<Line<'static>>) -> Self {
        Self::new(title, Box::new(move |_| lines.clone()))
    }

    pub fn preview(mut self, destination: String, action: Action) -> Self {
        self.preview = Some(Preview {
            destination,
            action,
            painted: false,
            confirmed: false,
            other: None,
            switched: false,
        });
        self
    }

    /// Another preview, which Tab asks for.
    pub fn or(mut self, name: &'static str, action: Action) -> Self {
        if let Some(preview) = &mut self.preview {
            preview.other = Some((name, action));
        }
        self
    }

    pub fn switch(&mut self) {
        if let Some(preview) = &mut self.preview {
            preview.switched = preview.other.is_some();
        }
    }

    pub fn confirm(&mut self) {
        if let Some(preview) = &mut self.preview {
            preview.confirmed = preview.painted;
        }
    }

    pub fn take(&mut self) -> Option<Action> {
        if let Some(preview) = &mut self.preview
            && std::mem::take(&mut preview.switched)
        {
            return preview.other.take().map(|(_, action)| action);
        }
        self.preview
            .take_if(|preview| preview.confirmed)
            .map(|preview| preview.action)
    }

    pub fn panel(&mut self, width: u16) -> Panel {
        let mut title = Line::styled(format!(" {}", self.title), theme::BOLD);
        let foot = if let Some(preview) = &mut self.preview {
            // If the full title doesn't fit, at least show the unique,
            // qualified destination before enabling confirmation.
            if title.width() > usize::from(width) {
                title = Line::styled(format!(" {}", preview.destination), theme::BOLD);
            }
            let keys = " Ctrl+Y confirm · Esc cancel";
            preview.painted = title.width().max(keys.chars().count()) <= usize::from(width);
            if preview.painted {
                let other = preview.other.as_ref();
                let other = other.map_or(String::new(), |(name, _)| format!(" · Tab {name}"));
                vec![
                    Line::styled(
                        " Review for private text. Notes go with your next message.",
                        theme::WARN,
                    ),
                    Line::styled(format!("{keys}{other} · ↑↓ scroll"), theme::BOLD),
                ]
            } else {
                vec![
                    Line::styled(" Widen terminal to confirm", theme::WARN),
                    Line::styled(" Esc cancel", theme::DIM),
                ]
            }
        } else {
            vec![
                Line::raw(""),
                Line::styled(" ↑↓ pgup pgdn scroll · esc close", theme::DIM),
            ]
        };
        let lines = (self.write)(width.saturating_sub(1).max(1));
        Panel {
            head: vec![title],
            lines: lines.into_iter().map(|line| (None, line)).collect(),
            focus: None,
            cursor: None,
            foot,
        }
    }
}

/// A line of a name and its value, as `/status` shows them.
pub fn pair(name: &str, value: impl Into<String>) -> Line<'static> {
    Line::from(vec![
        Span::styled(format!(" {name:<16}"), theme::DIM),
        Span::raw(value.into()),
    ])
}

pub fn heading(text: &str) -> Line<'static> {
    Line::styled(format!(" {text}"), theme::BOLD)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn handoff_cannot_be_confirmed_before_rendering_or_with_an_unreadable_destination() {
        let action = Action::Handoff(0, "confirmed notes".into());
        let mut r = Reader::fixed(
            "Handoff preview · cloud · codex",
            vec![Line::raw("confirmed notes")],
        )
        .preview("cloud:codex".into(), action.clone());
        r.confirm();
        assert_eq!(r.take(), None);
        let _ = r.panel(16);
        r.confirm();
        assert_eq!(r.take(), None);
        let _ = r.panel(80);
        r.confirm();
        assert_eq!(r.take(), Some(action));
        assert_eq!(r.take(), None);
    }
}
