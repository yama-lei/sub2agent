//! The message being written: shell mode, pastes, the history of sent
//! messages and the stash.

use std::path::PathBuf;

use crossterm::event::{KeyCode, KeyEvent, KeyModifiers};
use sub_core::Queued;

use crate::attach::Attachments;
use crate::editor::Editor;
use crate::history::{self, Entry};

/// The in-memory parts of the composer that belong to a conversation.
/// A placeholder must move together with the paste or image it refers to.
#[derive(Default)]
pub(crate) struct Draft {
    editor: Editor,
    shell: bool,
    attachments: Attachments,
    stash: Option<String>,
}

#[derive(Debug, Default)]
pub struct Composer {
    pub editor: Editor,
    /// The text is a command for the shell (`!`).
    pub shell: bool,
    pub attachments: Attachments,
    /// The sent messages of all folders, oldest first.
    pub history: Vec<Entry>,
    pub cwd: PathBuf,
    /// Where the history is kept; none keeps it in memory only.
    pub file: Option<PathBuf>,
    browsing: Option<Browsing>,
    /// A draft put aside with Ctrl+S.
    pub stash: Option<String>,
    /// Shell mode: the typed start and the history entry that Tab showed.
    completing: Option<(String, usize)>,
    /// The file is still being read; Up pressed meanwhile waits for it.
    reading: bool,
    early_up: bool,
}

#[derive(Debug)]
struct Browsing {
    index: usize,
    /// The text as shown, to see whether it was changed.
    shown: String,
    draft: String,
}

impl Composer {
    pub(crate) fn add_image(&mut self, image: crate::attach::Image) {
        let chip = self.attachments.image(image);
        self.editor.insert(&format!("{chip} "));
    }
    /// Keep the shared input history, but reset its cursor. A history
    /// search or completion must never restore the previous session's input.
    pub(crate) fn replace_draft(&mut self, draft: Draft) -> Option<Draft> {
        self.browsing = None;
        self.completing = None;
        self.early_up = false;
        let old = Draft {
            editor: std::mem::replace(&mut self.editor, draft.editor),
            shell: std::mem::replace(&mut self.shell, draft.shell),
            attachments: std::mem::replace(&mut self.attachments, draft.attachments),
            stash: std::mem::replace(&mut self.stash, draft.stash),
        };
        (!old.editor.is_empty() || old.shell || old.stash.is_some()).then_some(old)
    }

    pub fn new(cwd: PathBuf, file: Option<PathBuf>) -> Self {
        Self {
            cwd,
            reading: file.is_some(),
            file,
            ..Self::default()
        }
    }

    /// The text with `!` in front in shell mode.
    pub fn full(&self) -> String {
        if self.shell {
            format!("!{}", self.editor.text())
        } else {
            self.editor.text().to_string()
        }
    }

    /// Shows a text as typed: a leading `!` means shell mode.
    pub fn show(&mut self, text: &str) {
        match text.strip_prefix('!') {
            Some(command) => {
                self.shell = true;
                self.editor.set_text(command);
            }
            None => {
                self.shell = false;
                self.editor.set_text(text);
            }
        }
    }

    /// Takes the message out and remembers it, also on disk. Returns an
    /// error text if the history could not be written.
    pub fn submit(&mut self) -> (Queued, Option<String>) {
        let shell = std::mem::take(&mut self.shell);
        let text = self.editor.take();
        let typed = if shell {
            format!("!{text}")
        } else {
            text.clone()
        };
        let pastes = self.attachments.pastes(&typed);
        let entry = Entry::new(&self.cwd, typed, pastes);
        let error = self.remember(entry);
        let queued = if shell {
            Queued::Shell(text)
        } else {
            Queued::Message(self.attachments.message(text))
        };
        if self.editor.is_empty() && !shell {
            self.unstash();
        }
        (queued, error)
    }

    /// Empties the field; Up brings the text back.
    pub fn clear(&mut self) {
        let text = self.full();
        self.editor.take();
        self.shell = false;
        let pastes = self.attachments.pastes(&text);
        let mut entry = Entry::new(&self.cwd, text, pastes);
        // What was not sent may be what should never have been typed.
        entry.fresh = false;
        self.browsing = None;
        self.push(entry);
    }

    fn remember(&mut self, entry: Entry) -> Option<String> {
        self.browsing = None;
        if entry.text.trim().is_empty() || entry.text == "!" {
            return None;
        }
        let error = self
            .file
            .as_deref()
            .and_then(|file| history::append(file, &entry).err())
            .map(|error| format!("The history was not saved: {error}"));
        self.push(entry);
        error
    }

    fn push(&mut self, entry: Entry) {
        if entry.text.trim().is_empty() {
            return;
        }
        let last = self.history.iter().rev().find(|old| old.cwd == self.cwd);
        if last.is_none_or(|last| last.text != entry.text) {
            self.history.push(entry);
        }
    }

    /// Adds the entries read from disk before those of this run.
    pub fn loaded(&mut self, mut old: Vec<Entry>) {
        if let Some(browsing) = &mut self.browsing {
            browsing.index += old.len();
        }
        old.append(&mut self.history);
        self.history = old;
        self.reading = false;
        if std::mem::take(&mut self.early_up) && self.editor.is_empty() && self.browsing.is_none() {
            self.older();
        }
    }

    /// Whether the field shows an old message, as it was.
    pub fn recalled(&self) -> bool {
        self.browsing
            .as_ref()
            .is_some_and(|browsing| browsing.shown == self.full())
    }

    /// Puts `text` before the current draft.
    pub fn take_back(&mut self, texts: &[String]) {
        if texts.is_empty() {
            return;
        }
        let mut joined = texts.join("\n");
        let draft = self.full();
        if !draft.is_empty() {
            joined = format!("{joined}\n{draft}");
        }
        self.browsing = None;
        self.show(&joined);
    }

    /// Shows a message to edit and send again, unless something else is
    /// being typed. The text comes from the agent, so it is never a shell
    /// command.
    pub fn suggest(&mut self, text: &str) {
        if self.full().is_empty() {
            self.browsing = None;
            self.editor.set_text(text);
        }
    }

    /// Shows an old entry with its pastes.
    pub fn recall(&mut self, index: usize) {
        let Some(entry) = self.history.get(index) else {
            return;
        };
        let text = self.attachments.restore(&entry.text, &entry.pastes);
        self.show(&text);
    }

    fn mine(&self, index: usize) -> bool {
        self.history[index].cwd == self.cwd
    }

    fn older(&mut self) {
        let end = self
            .browsing
            .as_ref()
            .map_or(self.history.len(), |b| b.index);
        let Some(index) = (0..end).rev().find(|index| self.mine(*index)) else {
            return;
        };
        let draft = match self.browsing.take() {
            Some(browsing) => browsing.draft,
            None => self.full(),
        };
        self.go(index, draft);
    }

    fn newer(&mut self) {
        let Some(browsing) = self.browsing.take() else {
            return;
        };
        let next = (browsing.index + 1..self.history.len()).find(|index| self.mine(*index));
        match next {
            Some(index) => self.go(index, browsing.draft),
            None => self.show(&browsing.draft),
        }
    }

    fn go(&mut self, index: usize, draft: String) {
        self.recall(index);
        self.browsing = Some(Browsing {
            index,
            shown: self.full(),
            draft,
        });
    }

    /// Handles Up and Down; `width` is that of the text field.
    pub fn vertical(&mut self, key: KeyCode, width: u16) {
        match key {
            KeyCode::Up if !self.editor.up(width) => {
                self.early_up = self.reading && self.editor.is_empty();
                self.older();
            }
            KeyCode::Down if !self.editor.down(width) => self.newer(),
            _ => {}
        }
    }

    /// Ctrl+S: puts the draft aside, or brings it back.
    pub fn stash(&mut self) -> bool {
        if self.editor.is_empty() && !self.shell {
            return self.unstash();
        }
        self.stash = Some(self.full());
        self.editor.take();
        self.shell = false;
        true
    }

    fn unstash(&mut self) -> bool {
        match self.stash.take() {
            Some(text) => {
                self.show(&text);
                true
            }
            None => false,
        }
    }

    /// Tab in shell mode: the newest earlier command that starts with what
    /// was typed; again for the one before it. This folder's come first.
    pub fn complete_command(&mut self) -> bool {
        let typed = match &self.completing {
            Some((typed, _)) if self.recalled_command() => typed.clone(),
            _ => self.editor.text().to_string(),
        };
        let after = match &self.completing {
            Some((old, at)) if *old == typed && self.recalled_command() => Some(*at),
            _ => None,
        };
        let mut seen = Vec::new();
        let mut candidates = Vec::new();
        for mine in [true, false] {
            for (index, entry) in self.history.iter().enumerate().rev() {
                if (entry.cwd == self.cwd) != mine {
                    continue;
                }
                let Some(command) = entry.text.strip_prefix('!') else {
                    continue;
                };
                if command.starts_with(typed.as_str())
                    && command != typed
                    && !seen.contains(&command)
                {
                    seen.push(command);
                    candidates.push(index);
                }
            }
        }
        let next = match after {
            Some(at) => candidates
                .iter()
                .position(|index| *index == at)
                .and_then(|position| candidates.get(position + 1))
                .or(candidates.first()),
            None => candidates.first(),
        };
        let Some(&index) = next else {
            return false;
        };
        let command = self.history[index].text[1..].to_string();
        self.editor.set_text(&command);
        self.completing = Some((typed, index));
        true
    }

    fn recalled_command(&self) -> bool {
        self.completing
            .as_ref()
            .and_then(|(_, at)| self.history.get(*at))
            .is_some_and(|entry| entry.text[1..] == *self.editor.text())
    }
}

/// Whether the key asks for a line break instead of sending.
pub fn is_newline(key: &KeyEvent) -> bool {
    match key.code {
        KeyCode::Enter => key
            .modifiers
            .intersects(KeyModifiers::SHIFT | KeyModifiers::ALT),
        KeyCode::Char('j') => key.modifiers.contains(KeyModifiers::CONTROL),
        _ => false,
    }
}

/// Editing keys shared by the composer and form fields.
pub fn edit(editor: &mut Editor, key: &KeyEvent) -> bool {
    // Windows reports AltGr as Ctrl+Alt; those are ordinary characters.
    let alt_gr = key
        .modifiers
        .contains(KeyModifiers::CONTROL | KeyModifiers::ALT)
        && cfg!(windows);
    let ctrl = key.modifiers.contains(KeyModifiers::CONTROL) && !alt_gr;
    let alt = key.modifiers.contains(KeyModifiers::ALT) && !alt_gr;
    let word = ctrl || alt;
    match key.code {
        KeyCode::Char(c) if !ctrl && !alt => {
            editor.insert(c.encode_utf8(&mut [0; 4]));
        }
        KeyCode::Char('a') if ctrl => editor.home(),
        KeyCode::Char('e') if ctrl => editor.end(),
        KeyCode::Char('b') if ctrl => editor.left(),
        KeyCode::Char('f') if ctrl => editor.right(),
        KeyCode::Char('b') if alt => editor.word_left(),
        KeyCode::Char('f') if alt => editor.word_right(),
        KeyCode::Char('d') if alt => editor.kill_word_right(),
        KeyCode::Char('d') if ctrl => editor.delete(),
        KeyCode::Char('h') if ctrl => editor.backspace(),
        KeyCode::Char('w') if ctrl => editor.kill_big_word_left(),
        KeyCode::Char('u') if ctrl => editor.kill_to_line_start(),
        KeyCode::Char('k') if ctrl => editor.kill_to_line_end(),
        KeyCode::Char('y') if ctrl => editor.yank(),
        KeyCode::Char('y') if alt => editor.yank_older(),
        // Without the enhanced protocol Ctrl+_ arrives as Ctrl+7.
        KeyCode::Char('_' | '-' | '7' | '/') if ctrl => editor.undo(),
        // Unix suspends on Ctrl+Z; Windows cannot.
        KeyCode::Char('z') if ctrl && cfg!(windows) => editor.undo(),
        KeyCode::Char('z' | 'Z') if alt => editor.redo(),
        KeyCode::Left if word => editor.word_left(),
        KeyCode::Right if word => editor.word_right(),
        KeyCode::Left => editor.left(),
        KeyCode::Right => editor.right(),
        KeyCode::Home => editor.home(),
        KeyCode::End => editor.end(),
        KeyCode::Backspace if word => editor.kill_word_left(),
        KeyCode::Backspace => editor.backspace(),
        KeyCode::Delete if word => editor.kill_word_right(),
        KeyCode::Delete => editor.delete(),
        _ => return false,
    }
    true
}

#[cfg(test)]
mod tests {
    use super::*;

    fn composer() -> Composer {
        Composer::new(PathBuf::from("/w"), None)
    }

    fn send(c: &mut Composer, text: &str) {
        c.show(text);
        c.submit();
    }

    #[test]
    fn up_pressed_before_the_history_is_read_shows_it_once_read() {
        let mut c = Composer::new(PathBuf::from("/w"), Some(PathBuf::from("/h")));
        c.vertical(KeyCode::Up, 80);
        let old = Entry {
            cwd: PathBuf::from("/w"),
            text: "earlier".to_string(),
            ..Entry::default()
        };
        c.loaded(vec![old]);
        assert_eq!(c.full(), "earlier");
    }

    #[test]
    fn history_returns_to_the_draft_and_skips_other_folders() {
        let mut c = composer();
        send(&mut c, "one");
        c.cwd = PathBuf::from("/elsewhere");
        send(&mut c, "far");
        c.cwd = PathBuf::from("/w");
        send(&mut c, "!ls");
        c.editor.insert("draft");
        c.vertical(KeyCode::Up, 80);
        assert_eq!((c.full(), c.shell), ("!ls".to_string(), true));
        c.vertical(KeyCode::Up, 80);
        c.vertical(KeyCode::Up, 80);
        assert_eq!(c.full(), "one");
        c.vertical(KeyCode::Down, 80);
        c.vertical(KeyCode::Down, 80);
        assert_eq!(c.full(), "draft");
    }

    #[test]
    fn same_message_twice_is_one_entry_and_the_stash_comes_back() {
        let mut c = composer();
        send(&mut c, "a");
        send(&mut c, "a");
        assert_eq!(c.history.len(), 1);
        c.editor.insert("half");
        assert!(c.stash());
        assert!(c.editor.is_empty());
        send(&mut c, "b");
        assert_eq!(c.full(), "half", "back after sending");
    }

    #[test]
    fn tab_goes_through_earlier_commands() {
        let mut c = composer();
        for text in ["!git status", "!ls", "!git log", "!git log"] {
            send(&mut c, text);
        }
        c.show("!git");
        assert!(c.complete_command());
        assert_eq!(c.editor.text(), "git log");
        assert!(c.complete_command());
        assert_eq!(c.editor.text(), "git status");
        assert!(c.complete_command());
        assert_eq!(c.editor.text(), "git log");
        c.show("!nothing");
        assert!(!c.complete_command());
    }

    #[test]
    fn a_suggestion_is_never_a_shell_command_and_replaces_nothing() {
        let mut c = composer();
        c.suggest("!rm -rf x");
        assert_eq!((c.editor.text(), c.shell), ("!rm -rf x", false));
        let (queued, _) = c.submit();
        assert!(matches!(queued, Queued::Message(_)));
        c.editor.insert("typing");
        c.suggest("old");
        assert_eq!(c.full(), "typing");
    }
}
