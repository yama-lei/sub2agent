//! The terminal's title, and a notification when the agent is done or asks
//! something while the terminal is not looked at.

use std::io::Write;

/// Text that goes inside an escape sequence: never a control character, and
/// not too long.
fn clean(text: &str) -> String {
    crate::choices::one_line(text)
        .chars()
        .filter(|c| !c.is_control())
        .take(80)
        .collect()
}

/// Remembers the title, which is sent only when it changes.
#[derive(Default)]
pub struct Bell {
    title: String,
}

impl Bell {
    pub fn title(&mut self, out: &mut impl Write, title: &str) -> std::io::Result<()> {
        let title = clean(title);
        if title == self.title {
            return Ok(());
        }
        write!(out, "\x1b]0;{title}\x07")?;
        self.title = title;
        out.flush()
    }

    /// For a user who looks elsewhere: the terminal says so when it loses
    /// the focus, if it reports focus at all.
    pub fn ring(&self, out: &mut impl Write, message: &str) -> std::io::Result<()> {
        out.write_all(sequence(&clean(message)).as_bytes())?;
        out.flush()
    }
}

/// A desktop notification where the terminal is known to show one, else the
/// bell, which every terminal and tmux understand.
fn sequence(message: &str) -> String {
    let var = |name| std::env::var(name).unwrap_or_default();
    if std::env::var_os("TMUX").is_some() {
        return "\x07".to_string();
    }
    if std::env::var_os("KITTY_WINDOW_ID").is_some() {
        return format!("\x1b]99;;{message}\x1b\\");
    }
    match var("TERM_PROGRAM").as_str() {
        "iTerm.app" | "WezTerm" => format!("\x1b]9;{message}\x07"),
        "ghostty" => format!("\x1b]777;notify;sub;{message}\x07"),
        _ => "\x07".to_string(),
    }
}

/// Herdr Core gives each terminal an HC_TERMINAL_ID. Only report fixed
/// protocol words, never titles or agent-supplied text. Herdr picks the icon
/// by `app`: the agent in use, or sub2agent before one is chosen and for an
/// agent we do not know.
#[derive(Default)]
pub struct Herdr {
    last: &'static str,
    app: &'static str,
}

impl Herdr {
    pub fn update(&mut self, app: &crate::app::App) -> std::io::Result<()> {
        use crate::app::Stage;
        use sub_core::Phase;
        let state = if app.stage == Stage::Failed || app.phase() == Phase::Exited {
            "error"
        } else if app.stage == Stage::Login
            || app
                .dialog
                .as_ref()
                .is_some_and(|d| d.dialog.request().is_some())
        {
            "blocked"
        } else if matches!(app.phase(), Phase::Running | Phase::Cancelling) {
            "working"
        } else if app.stage == Stage::Open && matches!(self.last, "working" | "done") {
            "done"
        } else {
            "idle"
        };
        let name = app.known_agent().map_or("sub2agent", |agent| agent.herdr);
        if (self.last, self.app) != (state, name) {
            let mut out = std::io::stdout().lock();
            write!(out, "\x1b]7501;state={state}:app={name}\x1b\\")?;
            out.flush()?;
            self.last = state;
            self.app = name;
        }
        Ok(())
    }
}

impl Drop for Herdr {
    fn drop(&mut self) {
        let mut out = std::io::stdout().lock();
        let _ = out.write_all(b"\x1b]7501;state=clear\x1b\\");
        let _ = out.flush();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn titles_carry_no_escapes() {
        let mut bell = Bell::default();
        let mut out = Vec::new();
        bell.title(&mut out, "evil\x07\x1b]0;owned\u{9c} title")
            .ok();
        let text = String::from_utf8(out).unwrap_or_default();
        assert_eq!(text.matches('\x07').count(), 1, "{text:?}");
        assert_eq!(text.matches('\x1b').count(), 1, "{text:?}");
        let mut again = Vec::new();
        bell.title(&mut again, "evil\x07\x1b]0;owned\u{9c} title")
            .ok();
        assert!(again.is_empty(), "the same title is not sent twice");
    }
}
