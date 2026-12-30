//! Conversations the agents' own programs left in a folder, listed with
//! the Host's (spec §13.19). Nothing here takes the Host's lock.

use std::collections::HashSet;
use std::path::{Path, PathBuf};

use chrono::{DateTime, Utc};
use sha2::{Digest, Sha256};

use crate::agents::{Agent, SOURCE_LOCAL};
use crate::index::SessionRecord;

/// The last changed ones of each agent that a list shows.
pub(crate) const LISTED: usize = 50;
/// The outcome of a conversation no turn of which ran here. It must not
/// be empty: that would open a new one in its place.
pub(crate) const OUTCOME: &str = "history";

/// Where the agents' own programs keep their conversations.
#[derive(Debug, Clone, Default)]
pub struct NativeHomes {
    /// The user's home.
    pub home: PathBuf,
    /// `CLAUDE_CONFIG_DIR` and `CODEX_HOME`, as the agents get them.
    pub claude: Option<PathBuf>,
    pub codex: Option<PathBuf>,
}

impl NativeHomes {
    pub fn from_env(home: PathBuf) -> Self {
        let var = |key: &str| {
            let value = std::env::var_os(key)?;
            (!value.is_empty()).then(|| value.into())
        };
        Self {
            home,
            claude: var("CLAUDE_CONFIG_DIR"),
            codex: var("CODEX_HOME"),
        }
    }

    /// The folder of a local agent whose conversations can be read.
    pub(crate) fn place(&self, agent: &Agent) -> Option<Place> {
        if agent.source != SOURCE_LOCAL {
            return None;
        }
        let env = |key: &str| {
            let value = agent.env.get(key).filter(|v| !v.is_empty())?;
            Some(PathBuf::from(value.expose()))
        };
        let moved = match agent.harness.as_str() {
            "claude" => env("CLAUDE_CONFIG_DIR").or_else(|| self.claude.clone()),
            "codex" => env("CODEX_HOME").or_else(|| self.codex.clone()),
            _ => None,
        };
        let home = env("HOME").unwrap_or_else(|| self.home.clone());
        Some(Place {
            root: moved.or_else(|| sub_gate::native_root(&home, &agent.harness))?,
            agent: agent.id.clone(),
            harness: agent.harness.clone(),
        })
    }
}

/// Where one agent's conversations are.
pub(crate) struct Place {
    root: PathBuf,
    agent: String,
    harness: String,
}

pub(crate) struct Found {
    pub rec: SessionRecord,
    pub path: PathBuf,
    /// Another program may have it open.
    pub open: bool,
}

/// The conversations in `workspace`, the `limit` last changed per agent.
pub(crate) fn scan(places: &[Place], workspace: &str, limit: usize) -> Vec<Found> {
    let mut out = Vec::new();
    let mut seen = HashSet::new();
    for place in places {
        let cwd = Path::new(workspace);
        for s in sub_gate::native_sessions(&place.root, &place.harness, cwd, limit) {
            // Forks and copies can repeat an id.
            if !seen.insert((place.agent.clone(), s.id.clone())) {
                continue;
            }
            let changed: DateTime<Utc> = s.changed.into();
            let secret = sub_wire::privacy::likely_secret(&s.title);
            let rec = SessionRecord {
                id: id(&place.agent, &s.id),
                workspace: workspace.into(),
                source: SOURCE_LOCAL.into(),
                agent: place.agent.clone(),
                harness: place.harness.clone(),
                title: if secret { String::new() } else { s.title },
                created: changed,
                updated: changed,
                native_id: s.id,
                outcome: OUTCOME.into(),
            };
            out.push(Found {
                rec,
                path: s.path,
                open: s.open,
            });
        }
    }
    out
}

/// The same for the same conversation in every list, and like the others.
fn id(agent: &str, native: &str) -> String {
    let sum = Sha256::digest(format!("{agent}\0{native}"));
    let hex: String = sum[..12].iter().map(|b| format!("{b:02x}")).collect();
    format!("s_{hex}")
}
