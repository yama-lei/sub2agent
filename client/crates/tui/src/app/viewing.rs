//! Reading, selecting and copying what is on the screen.

use std::io::Write;
use std::time::Instant;

use crossterm::event::{KeyCode, KeyEvent, KeyModifiers, MouseEvent};
use ratatui::layout::Position;

use super::{App, HINT_TIME};
use crate::choices::one_line;
use crate::dialog::Dialog;
use crate::export;
use crate::page::{Action, Page};
use crate::picker::{Item, Picker};
use crate::reader::{Reader, pair};
use crate::select::{self, Press};
use crate::{browser, theme};

/// The transcript mode of Ctrl+O: everything unfolded, keys to move and search.
#[derive(Debug, Default)]
pub struct Reading {
    /// How blocks were folded before.
    folded: bool,
    /// The search being typed, if it is.
    pub typing: Option<String>,
    /// Whether the last search step found something.
    pub found: Option<bool>,
}

impl App {
    pub fn start_reading(&mut self) {
        let folded = self.transcript.expand(true);
        self.reading = Some(Reading {
            folded,
            ..Reading::default()
        });
    }

    fn stop_reading(&mut self) {
        if let Some(reading) = self.reading.take() {
            self.transcript.expand(reading.folded);
            self.transcript.mark.clear();
        }
    }

    pub fn reading_key(&mut self, key: KeyEvent) {
        let Some(reading) = &mut self.reading else {
            return;
        };
        let ctrl = key.modifiers.contains(KeyModifiers::CONTROL);
        if ctrl && matches!(key.code, KeyCode::Char('o' | 'c')) {
            return self.stop_reading();
        }
        if let Some(query) = &mut reading.typing {
            match key.code {
                KeyCode::Enter => {
                    let query = std::mem::take(query);
                    reading.typing = None;
                    self.transcript.mark = query;
                    self.find_next(true);
                }
                KeyCode::Esc => reading.typing = None,
                KeyCode::Backspace => {
                    query.pop();
                }
                KeyCode::Char('u') if ctrl => query.clear(),
                KeyCode::Char(c) if !ctrl => query.push(c),
                _ => {}
            }
            return;
        }
        match key.code {
            KeyCode::Char('u') if ctrl => self.transcript.page(-1),
            KeyCode::Char('d') if ctrl => self.transcript.page(1),
            KeyCode::Char('l') if ctrl => self.redraw = true,
            _ if ctrl => {}
            KeyCode::Char('q') | KeyCode::Esc => self.stop_reading(),
            KeyCode::Char('?') => {
                let lines = vec![
                    pair("{ / }", "previous / next prompt"),
                    pair("/ then Enter", "search the conversation"),
                    pair("n / N", "next / previous match"),
                    pair("j / k", "down / up one line"),
                    pair("PgDn / PgUp", "down / up half a screen"),
                    pair("Space / b", "down / up a screen"),
                    pair("g / G", "top / follow new output"),
                    pair("q, Esc, Ctrl+C", "leave transcript view"),
                ];
                self.show_page(|id| Page::reader(id, Reader::fixed("Transcript shortcuts", lines)));
            }
            KeyCode::Char('{' | '}') => {
                let blocks = self.session.as_ref().unwrap_or(&self.lobby).blocks();
                self.transcript
                    .jump_prompt(key.code == KeyCode::Char('}'), blocks);
            }
            KeyCode::Char('/') => reading.typing = Some(String::new()),
            KeyCode::Char('n') => self.find_next(true),
            KeyCode::Char('N') => self.find_next(false),
            KeyCode::Char('j') | KeyCode::Down => self.transcript.scroll(1),
            KeyCode::Char('k') | KeyCode::Up => self.transcript.scroll(-1),
            KeyCode::Char('g') | KeyCode::Home => self.transcript.show_top(),
            KeyCode::Char('G') | KeyCode::End => self.transcript.follow(),
            KeyCode::Char(' ') => self.transcript.full_page(1),
            KeyCode::Char('b') => self.transcript.full_page(-1),
            KeyCode::PageUp => self.transcript.page(-1),
            KeyCode::PageDown => self.transcript.page(1),
            _ => {}
        }
    }

    fn find_next(&mut self, forward: bool) {
        let query = self.transcript.mark.clone();
        let blocks = self.session.as_ref().unwrap_or(&self.lobby).blocks();
        let found = self.transcript.find(&query, forward, blocks);
        if let Some(reading) = &mut self.reading {
            reading.found = Some(found);
        }
    }

    /// The left button went down: a click, or the start of a selection.
    pub fn press(&mut self, mouse: &MouseEvent, now: Instant) {
        let at = Position::new(mouse.column, mouse.row);
        if let Some(open) = &mut self.dialog
            && !matches!(open.dialog, Dialog::Form(_))
            && let Some((_, digit)) = self.places.answers.iter().find(|(y, _)| *y == at.y)
        {
            // Not before the question can be answered at all.
            if open.guard.open(now)
                && let Some(answer) = open.dialog.click(*digit)
            {
                self.answered(answer, now);
            }
            return;
        }
        let press = self.selection.down(at, now);
        if press != Press::Single {
            self.selection.widen(&self.screen, &press);
        }
    }

    /// The left button came up: copies a selection, or clicks.
    pub fn release(&mut self, mouse: &MouseEvent, now: Instant) {
        if !self.selection.is_pressed() {
            return;
        }
        if self.selection.up() {
            let text = self.selection.text(&self.screen);
            return self.copied(text, now);
        }
        let at = Position::new(mouse.column, mouse.row);
        if mouse.modifiers.contains(KeyModifiers::CONTROL) {
            if let Some(url) = select::link_at(&self.screen, at) {
                match browser::open(&url) {
                    Ok(()) => self.say("Opened in the browser", theme::DIM, now, HINT_TIME),
                    Err(error) => self.warn(format!("The browser did not start: {error}"), now),
                }
            }
            return;
        }
        let blocks = self.session.as_ref().unwrap_or(&self.lobby).blocks();
        let area = self.places.composer;
        if !self.transcript.click(at.x, at.y, blocks) && area.contains(at) && self.dialog.is_none()
        {
            self.composer.editor.click(
                area.width,
                usize::from(at.y - area.y) + self.places.composer_scroll,
                at.x - area.x,
            );
        }
    }

    /// Text for the clipboard, from something the user did.
    pub fn copied(&mut self, text: String, now: Instant) {
        if text.is_empty() {
            return;
        }
        let count = text.chars().count();
        self.copy = Some(text);
        let plural = if count == 1 { "" } else { "s" };
        self.say(
            format!("Copied {count} character{plural}"),
            theme::OK,
            now,
            HINT_TIME,
        );
    }

    /// `/copy [N]`: the N-th reply from the newest, or a piece of code in it.
    pub fn copy_reply(&mut self, input: &str, now: Instant) {
        let number = match input {
            "" => Some(1),
            text => text.parse::<usize>().ok().filter(|n| *n > 0),
        };
        let Some(number) = number else {
            return self.warn("/copy takes the number of a reply: 1 is the newest", now);
        };
        let replies = export::replies(self.blocks());
        let Some(reply) = replies.get(number - 1).map(|reply| reply.to_string()) else {
            return self.warn("There is no such reply", now);
        };
        let code = export::code_blocks(&reply);
        if code.is_empty() {
            return self.copied(reply, now);
        }
        let lines = |text: &str| format!("{} lines", text.lines().count());
        let mut items = vec![Item {
            label: "The whole reply".to_string(),
            detail: lines(&reply),
            hidden: String::new(),
            current: false,
            action: Action::Copy(reply.clone()),
        }];
        items.extend(code.into_iter().map(|code| {
            Item {
                label: one_line(
                    code.text
                        .lines()
                        .find(|l| !l.trim().is_empty())
                        .unwrap_or(""),
                ),
                detail: [code.language.as_str(), &lines(&code.text)]
                    .iter()
                    .filter(|part| !part.is_empty())
                    .copied()
                    .collect::<Vec<_>>()
                    .join(" · "),
                hidden: String::new(),
                current: false,
                action: Action::Copy(code.text),
            }
        }));
        let picker = Picker::new("Copy", "copy", items);
        self.show_page(|id| Page::picker(id, picker));
    }

    /// `/export [file]`: the conversation as Markdown.
    pub fn export(&mut self, input: &str, now: Instant) {
        let title = self.session.as_ref().and_then(|s| s.title());
        let text = export::markdown(title, &self.agent_name(), self.blocks());
        if !input.is_empty() {
            return self.save(input, &text, now);
        }
        let name = format!(
            "conversation-{}.md",
            chrono::Local::now().format("%Y-%m-%d-%H%M%S")
        );
        let items = vec![
            Item {
                label: "Copy to the clipboard".to_string(),
                detail: String::new(),
                hidden: String::new(),
                current: false,
                action: Action::Copy(text.clone()),
            },
            Item {
                label: format!("Save as {name}"),
                detail: "in this folder".to_string(),
                hidden: String::new(),
                current: false,
                action: Action::Save(name, text),
            },
        ];
        let picker = Picker::new("Export the conversation", "choose", items);
        self.show_page(|id| Page::picker(id, picker));
    }

    /// Writes a new file; an existing one is never replaced.
    pub fn save(&mut self, name: &str, text: &str, now: Instant) {
        let path = self.cwd.join(name);
        let written = std::fs::OpenOptions::new()
            .write(true)
            .create_new(true)
            .open(&path)
            .and_then(|mut file| file.write_all(text.as_bytes()));
        match written {
            Ok(()) => {
                let shown = one_line(&path.display().to_string());
                self.say(format!("Saved {shown}"), theme::OK, now, HINT_TIME);
            }
            Err(error) => self.warn(format!("Not saved: {error}"), now),
        }
    }
}
