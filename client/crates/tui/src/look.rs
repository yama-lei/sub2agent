//! `/theme`: dark, light or no colour, kept in the state folder.
//!
//! Everything is drawn in the dark colours, which come from the terminal's
//! palette, and changed cell by cell afterwards: so no painter needs to know
//! the theme.

use std::io::Write;
use std::path::PathBuf;

use ratatui::buffer::Buffer;
use ratatui::style::Color;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub enum Look {
    #[default]
    Dark,
    Light,
    Plain,
}

impl Look {
    pub const ALL: [Look; 3] = [Look::Dark, Look::Light, Look::Plain];

    pub fn name(self) -> &'static str {
        match self {
            Look::Dark => "Dark",
            Look::Light => "Light",
            Look::Plain => "No colour",
        }
    }

    fn key(self) -> &'static str {
        match self {
            Look::Dark => "dark",
            Look::Light => "light",
            Look::Plain => "none",
        }
    }
}

/// `NO_COLOR` wins over what was chosen (no-color.org).
pub fn no_color() -> bool {
    std::env::var_os("NO_COLOR").is_some_and(|value| !value.is_empty())
}

fn file() -> Option<PathBuf> {
    let config = sub_wire::config::default_client_path().ok()?;
    if config.file_name()? != "config.toml" {
        return Some(crate::history::state_dir()?.join("theme.json"));
    }
    let state = std::env::var_os("XDG_STATE_HOME")
        .filter(|dir| !dir.is_empty())
        .map(PathBuf::from)
        .or_else(|| {
            let home = std::env::var_os("HOME").or_else(|| std::env::var_os("USERPROFILE"))?;
            Some(PathBuf::from(home).join(".local").join("state"))
        })?;
    Some(state.join("sub2agent").join("tui.json"))
}

fn read() -> serde_json::Map<String, serde_json::Value> {
    let text = file().and_then(|path| std::fs::read_to_string(path).ok());
    text.and_then(|text| serde_json::from_str(&text).ok())
        .unwrap_or_default()
}

/// What was chosen last; dark if nothing or something unknown was.
pub fn saved() -> Look {
    let chosen = read();
    let key = chosen.get("theme").and_then(serde_json::Value::as_str);
    Look::ALL
        .into_iter()
        .find(|look| Some(look.key()) == key)
        .unwrap_or_default()
}

/// The look to draw with.
pub fn current(chosen: Look) -> Look {
    if no_color() { Look::Plain } else { chosen }
}

pub fn save(look: Look) -> std::io::Result<()> {
    let path = file().ok_or_else(|| std::io::Error::other("no home folder"))?;
    let mut chosen = read();
    chosen.insert("theme".into(), look.key().into());
    let text = serde_json::to_string_pretty(&chosen).map_err(std::io::Error::other)?;
    let dir = path
        .parent()
        .ok_or_else(|| std::io::Error::other("no folder"))?;
    let mut folder = std::fs::DirBuilder::new();
    folder.recursive(true);
    #[cfg(unix)]
    std::os::unix::fs::DirBuilderExt::mode(&mut folder, 0o700);
    folder.create(dir)?;
    // Written next to it and renamed: a crash leaves the old file whole.
    let temp = path.with_extension("json.tmp");
    let mut options = std::fs::OpenOptions::new();
    options.write(true).create(true).truncate(true);
    #[cfg(unix)]
    std::os::unix::fs::OpenOptionsExt::mode(&mut options, 0o600);
    let mut out = options.open(&temp)?;
    out.write_all(text.as_bytes())?;
    out.sync_all()?;
    std::fs::rename(&temp, &path)
}

/// Changes the dark colours of a drawn screen into those of `look`.
pub fn paint(look: Look, buffer: &mut Buffer) {
    if look == Look::Dark {
        return;
    }
    for cell in &mut buffer.content {
        if look == Look::Plain {
            cell.fg = Color::Reset;
            cell.bg = Color::Reset;
            cell.underline_color = Color::Reset;
            continue;
        }
        cell.fg = match cell.fg {
            // Navigation and the input rules share the same hue on white.
            Color::Indexed(79) => Color::Indexed(23),
            Color::Indexed(111) => Color::Indexed(25),
            Color::Indexed(240) => Color::Indexed(250),
            // The fur of Shades.
            Color::Indexed(230) => Color::Indexed(180),
            // Too pale on white.
            Color::Cyan => Color::Blue,
            Color::Yellow => Color::Indexed(130),
            Color::DarkGray => Color::Gray,
            other => other,
        };
        cell.bg = match cell.bg {
            Color::Indexed(235) => Color::Indexed(254),
            Color::Indexed(230) => Color::Indexed(180),
            // The backgrounds of added and removed lines.
            Color::Indexed(22) => Color::Indexed(194),
            Color::Indexed(52) => Color::Indexed(224),
            Color::Indexed(28) => Color::Indexed(157),
            Color::Indexed(88) => Color::Indexed(217),
            other => other,
        };
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use ratatui::layout::Rect;
    use ratatui::style::Style;

    #[test]
    fn no_colour_keeps_bold_and_drops_colours() {
        let mut buffer = Buffer::empty(Rect::new(0, 0, 2, 1));
        let style = Style::new()
            .fg(Color::Red)
            .bg(Color::Indexed(22))
            .add_modifier(ratatui::style::Modifier::BOLD);
        buffer.set_string(0, 0, "ab", style);
        let mut light = buffer.clone();
        paint(Look::Plain, &mut buffer);
        assert_eq!(buffer.content[0].fg, Color::Reset);
        assert_eq!(buffer.content[0].bg, Color::Reset);
        assert!(
            buffer.content[0]
                .modifier
                .contains(ratatui::style::Modifier::BOLD)
        );
        paint(Look::Light, &mut light);
        assert_eq!(light.content[1].bg, Color::Indexed(194));
        assert_eq!(light.content[1].fg, Color::Red);
    }

    #[test]
    fn a_selected_row_has_a_marker_and_weight_in_every_theme() {
        let mut buffer = Buffer::empty(Rect::new(0, 0, 4, 1));
        buffer.set_string(0, 0, "❯ A", crate::theme::FOCUS);
        for look in Look::ALL {
            let mut row = buffer.clone();
            paint(look, &mut row);
            let selected = &row.content[0];
            assert_eq!(selected.symbol(), "❯");
            assert!(selected.modifier.contains(ratatui::style::Modifier::BOLD));
            if look != Look::Plain {
                assert_ne!(selected.fg, selected.bg);
            }
            if look == Look::Light {
                assert_ne!(selected.fg, buffer.content[0].fg);
                assert_ne!(selected.bg, buffer.content[0].bg);
            }
        }
    }
}
