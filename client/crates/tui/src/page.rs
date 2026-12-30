//! The pages that take the composer's place: `/settings`, `/account`, lists
//! to choose from and text to read.

use std::path::PathBuf;
use std::pin::Pin;

use acp_client::{AcpError, schema as acp};
use crossterm::event::{KeyCode, KeyEvent, KeyModifiers};
use ratatui::text::Line;
use sub_api::ApiError;
use sub_wire::Secret;
use sub_wire::config::ConfigError;
use sub_wire::proto::{MeResponse, QuotaResponse, UsageResponse};

use crate::account::Account;
use crate::changes::{self, Change};
use crate::look::Look;
use crate::picker::Picker;
use crate::reader::Reader;
use crate::sessions;
use crate::settings::Settings;

/// A request to the server or the agent, run outside the interface.
pub type Work = Pin<Box<dyn Future<Output = Reply> + Send>>;

/// A key the server knows, and where.
pub struct SignIn {
    pub server: String,
    pub token: Secret,
    pub sync: bool,
}

pub enum Reply {
    /// API credentials are written only by the page that requested verification.
    Verified(Result<SignIn, ApiError>),
    /// Whether cloud sync is on now.
    Sync(Result<bool, ApiError>),
    Me(Result<MeResponse, ApiError>),
    /// Of so many days.
    Usage(u32, Result<UsageResponse, ApiError>),
    Quota(Result<QuotaResponse, ApiError>),
    QuotaRead(Result<QuotaResponse, ApiError>),
    Sessions(Result<Vec<acp::SessionInfo>, AcpError>),
    Deleted(acp::SessionId, Result<(), AcpError>),
    /// The top of the repository and what changed below it.
    Changes(Result<(PathBuf, Vec<Change>), String>),
}

/// What was chosen on a page, for the rest of the interface to do.
#[derive(Debug, Clone, PartialEq)]
pub enum Action {
    Reopen(Box<acp::SessionInfo>),
    Delete(acp::SessionId),
    Copy(String),
    /// A new file in the working folder, and its text.
    Save(String, String),
    /// Show how this file of the repository changed.
    Diff(PathBuf, String),
    Theme(Look),
    /// The agent at this place in the list; whether the conversation goes
    /// along, once asked.
    Agent(usize, Option<bool>),
    /// Set the server and key, then come back to the list of agents.
    Connect,
    /// Preview the handoff to the agent at this place, with the project's
    /// earlier conversations or without.
    Review(usize, bool),
    /// Frozen preview, only produced by an explicit confirmation.
    Handoff(usize, String),
    /// What the exit dialog chose.
    Leave(crate::app::Leave),
}

pub struct Page {
    /// Tells the answers for this page from those for an earlier one.
    pub id: u64,
    pub scroll: usize,
    kind: Kind,
}

enum Kind {
    Settings(Box<Settings>),
    Account(Box<Account>),
    Picker(Box<Picker>),
    Reader(Box<Reader>),
}

pub struct Panel {
    /// Stays above the lines when they scroll.
    pub head: Vec<Line<'static>>,
    /// With the index of the item a line belongs to.
    pub lines: Vec<(Option<usize>, Line<'static>)>,
    /// The line that must be in view.
    pub focus: Option<usize>,
    /// The column of the cursor in that line, or in the last one of `head`.
    pub cursor: Option<u16>,
    /// Two lines.
    pub foot: Vec<Line<'static>>,
}

impl Page {
    pub fn is_settings(&self) -> bool {
        matches!(self.kind, Kind::Settings(_))
    }

    pub fn settings(id: u64) -> Result<Self, ConfigError> {
        Ok(Self {
            id,
            scroll: 0,
            kind: Kind::Settings(Box::new(Settings::open()?)),
        })
    }

    pub fn account(id: u64) -> Result<Self, ConfigError> {
        Ok(Self {
            id,
            scroll: 0,
            kind: Kind::Account(Box::new(Account::open()?)),
        })
    }

    pub fn picker(id: u64, picker: Picker) -> Self {
        Self {
            id,
            scroll: 0,
            kind: Kind::Picker(Box::new(picker)),
        }
    }

    pub fn reader(id: u64, reader: Reader) -> Self {
        Self {
            id,
            scroll: 0,
            kind: Kind::Reader(Box::new(reader)),
        }
    }

    pub fn picker_mut(&mut self) -> Option<&mut Picker> {
        match &mut self.kind {
            Kind::Picker(picker) => Some(picker),
            _ => None,
        }
    }

    /// What was chosen since the last call.
    pub fn action(&mut self) -> Option<Action> {
        match &mut self.kind {
            Kind::Picker(picker) => picker.take(),
            Kind::Reader(reader) => reader.take(),
            _ => None,
        }
    }

    /// What the page wants from the server since the last call.
    pub fn work(&mut self) -> Vec<Work> {
        match &mut self.kind {
            Kind::Settings(settings) => std::mem::take(&mut settings.work),
            Kind::Account(account) => std::mem::take(&mut account.work),
            Kind::Picker(_) | Kind::Reader(_) => Vec::new(),
        }
    }

    /// `open` is the conversation behind the page.
    pub fn answer(&mut self, answer: Reply, open: Option<&acp::SessionId>) {
        match &mut self.kind {
            Kind::Settings(settings) => settings.answer(answer),
            Kind::Account(account) => account.answer(answer),
            Kind::Picker(picker) => match answer {
                Reply::Changes(changes) => changes::answer(picker, changes),
                answer => sessions::answer(picker, answer, open),
            },
            Kind::Reader(_) => {}
        }
    }

    pub fn key(&mut self, key: &KeyEvent) {
        match &mut self.kind {
            Kind::Settings(settings) => settings.key(key),
            Kind::Picker(picker) => picker.key(key),
            Kind::Reader(reader)
                if key.modifiers == KeyModifiers::CONTROL && key.code == KeyCode::Char('y') =>
            {
                reader.confirm();
            }
            Kind::Reader(reader) if key.code == KeyCode::Tab => reader.switch(),
            Kind::Account(_) | Kind::Reader(_) if !matches!(key.modifiers, KeyModifiers::NONE) => {}
            Kind::Account(_) | Kind::Reader(_) => match key.code {
                KeyCode::Up => self.wheel(-1),
                KeyCode::Down => self.wheel(1),
                KeyCode::PageUp => self.wheel(-10),
                KeyCode::PageDown => self.wheel(10),
                KeyCode::Home => self.scroll = 0,
                KeyCode::End => self.scroll = usize::MAX,
                _ => {
                    if let Kind::Account(account) = &mut self.kind {
                        account.key(key);
                    }
                }
            },
        }
    }

    /// Whether Esc leaves the page, and not just something on it.
    pub fn escape(&mut self) -> bool {
        match &mut self.kind {
            Kind::Settings(settings) => !settings.cancel_edit(),
            Kind::Picker(picker) => !picker.cancel(),
            Kind::Account(_) | Kind::Reader(_) => true,
        }
    }

    pub fn wheel(&mut self, rows: isize) {
        match &mut self.kind {
            Kind::Settings(settings) => settings.step(rows > 0),
            Kind::Picker(picker) => picker.step(rows > 0),
            Kind::Account(_) | Kind::Reader(_) => {
                self.scroll = self.scroll.saturating_add_signed(rows);
            }
        }
    }

    pub fn click(&mut self, index: usize) {
        match &mut self.kind {
            Kind::Settings(settings) => settings.click(index),
            Kind::Picker(picker) => picker.click(index),
            Kind::Account(_) | Kind::Reader(_) => {}
        }
    }

    pub fn paste(&mut self, text: &str) {
        match &mut self.kind {
            Kind::Settings(settings) => settings.paste(text),
            Kind::Picker(picker) => picker.paste(text),
            Kind::Account(_) | Kind::Reader(_) => {}
        }
    }

    pub fn panel(&mut self, width: u16) -> Panel {
        match &mut self.kind {
            Kind::Settings(settings) => settings.panel(width),
            Kind::Account(account) => account.panel(width),
            Kind::Picker(picker) => picker.panel(width),
            Kind::Reader(reader) => reader.panel(width),
        }
    }
}
