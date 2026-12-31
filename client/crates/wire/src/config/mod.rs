//! The client's `config.toml` (mode 0600), shared with the Go client: both
//! read and write the same file.
//!
//! Both refuse a key given twice in different case (`shell` and `Shell`) and an
//! `env` that is not a table.

mod duration;
mod error;
mod file;
mod read;
mod write;

pub use error::ConfigError;
pub use file::{
    CUSTOM_STATE_DIR, MACHINE_ID_FILE, client_state_dir, default_client_path, load_client,
    load_client_with, machine_id, read_client_file, update_client, write_client,
};

use std::collections::{BTreeMap, BTreeSet};
use std::time::Duration;

use crate::secret::Secret;

/// The client configuration. Unset keys have the values of `default()`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ClientConfig {
    pub server: String,
    /// `SUB2AGENT_TOKEN` overrides it.
    pub token: Secret,
    pub default_agent: String,
    /// "pty" or "acp"; not checked, as in Go.
    pub default_mode: String,
    pub policy: PolicyConfig,
    pub tools: ToolsConfig,
    pub project: ProjectConfig,
    pub transcript: TranscriptConfig,
    pub terminal: TerminalConfig,
    pub tui: TuiConfig,
    /// The agents Local Host runs on this machine.
    pub local: LocalConfig,
    /// How often to ping the server, as a Go duration; see
    /// [`ClientConfig::keepalive_interval`].
    pub keepalive: String,
}

/// The client's local gate. It asks nobody: the harness asks before a tool
/// runs, and these rules hold whatever the server sends.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PolicyConfig {
    pub shell: ShellPolicy,
    pub deny_paths: Vec<String>,
    pub add_dirs: Vec<String>,
}

/// A setting with a fixed set of words. Another word is an error, never read
/// as a default.
macro_rules! word_enum {
    ($(#[$meta:meta])* $name:ident, $what:literal, { $($(#[$vmeta:meta])* $variant:ident = $text:literal),* $(,)? }) => {
        $(#[$meta])*
        #[derive(Debug, Clone, Copy, PartialEq, Eq)]
        pub enum $name {
            $($(#[$vmeta])* $variant,)*
        }

        impl $name {
            pub const ALL: &[Self] = &[$(Self::$variant),*];

            pub fn as_str(self) -> &'static str {
                match self {
                    $(Self::$variant => $text,)*
                }
            }
        }

        impl std::str::FromStr for $name {
            type Err = ConfigError;

            fn from_str(text: &str) -> Result<Self, ConfigError> {
                Self::ALL.iter().copied().find(|v| v.as_str() == text).ok_or_else(|| {
                    let want: Vec<_> = Self::ALL.iter().map(|v| v.as_str()).collect();
                    ConfigError::Invalid(format!("{} = {text:?}: want one of {want:?}", $what))
                })
            }
        }
    };
}

word_enum! {
    ShellPolicy, "policy.shell", {
        Allow = "allow",
        /// Refuses every shell command the agent sends.
        Deny = "deny",
    }
}

word_enum! {
    /// Local echo prediction.
    Predict, "terminal.predict", {
        /// Only while the echo round trip is slow.
        Adaptive = "adaptive",
        Always = "always",
        /// The remote PTY passes through untouched.
        Never = "never",
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ToolsConfig {
    /// "auto", "claude", "codex", "gemini", "pi" or "generic".
    pub profile: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ProjectConfig {
    pub sync_instructions: bool,
    pub sync_skills: bool,
    pub sync_safe_settings: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TranscriptConfig {
    pub mirror_local: bool,
    pub rewrite_tool_names: bool,
    /// This login syncs with the server's archive. The key that opens the
    /// archive stays there; the server has the last word.
    pub sync: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TerminalConfig {
    pub predict: Predict,
}

/// Preferences for the full-screen client. Unset fields stay absent when
/// a different command (e.g. login) writes an existing config back.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct TuiConfig {
    /// No override: use the last palette saved by the interface.
    pub theme: Option<TuiTheme>,
    /// Terminal notifications. When unset, notify only when unfocused.
    pub notify: Option<bool>,
    /// How tool calls are laid out; cards when unset.
    pub layout: Option<TuiLayout>,
    /// Whether an npm installation updates itself; it does when unset.
    pub auto_update: Option<bool>,
}

word_enum! {
    TuiTheme, "tui.theme", {
        Dark = "dark",
        Light = "light",
        Plain = "none",
    }
}

word_enum! {
    #[derive(Default)]
    TuiLayout, "tui.layout", {
        /// A coloured rail beside what a call has to show.
        #[default]
        Cards = "cards",
        /// The same without the rail.
        Compact = "compact",
    }
}

/// Local agents. An entry whose id names a built-in agent replaces it.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct LocalConfig {
    pub agents: Vec<LocalAgent>,
}

/// An ACP agent Local Host starts with the user's own login.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct LocalAgent {
    pub id: String,
    pub name: String,
    /// The program and its arguments. It speaks ACP on stdio, or codex's
    /// app-server protocol when `translate` is "codex". With "opencode" it
    /// is `opencode acp`, whose gaps Local Host fills in.
    pub command: Vec<String>,
    /// Secret because API keys are passed this way.
    pub env: BTreeMap<String, Secret>,
    pub translate: String,
    /// Prompt content accepted beyond text: "image", "audio",
    /// "embedded_context".
    pub prompt: Vec<String>,
    pub disabled: bool,
}

impl Default for ClientConfig {
    fn default() -> Self {
        Self {
            server: "ws://127.0.0.1:8443/v1/session".into(),
            token: Secret::default(),
            default_agent: "claude".into(),
            default_mode: "pty".into(),
            policy: PolicyConfig {
                shell: ShellPolicy::Allow,
                deny_paths: ["~/.ssh", "~/.aws", "~/.gnupg", "~/.config/sub2agent"]
                    .map(String::from)
                    .into(),
                add_dirs: Vec::new(),
            },
            tools: ToolsConfig {
                profile: "auto".into(),
            },
            project: ProjectConfig {
                sync_instructions: true,
                sync_skills: true,
                sync_safe_settings: true,
            },
            transcript: TranscriptConfig {
                mirror_local: true,
                rewrite_tool_names: true,
                sync: false,
            },
            terminal: TerminalConfig {
                predict: Predict::Adaptive,
            },
            tui: TuiConfig::default(),
            local: LocalConfig::default(),
            keepalive: String::new(),
        }
    }
}

impl ClientConfig {
    /// Checks what the types do not. Loading and every writer use it, so a
    /// value that would not load is never written.
    pub fn validate(&self) -> Result<(), ConfigError> {
        let mut seen = BTreeSet::new();
        for (i, agent) in self.local.agents.iter().enumerate() {
            let id = &agent.id;
            let bad = |why: String| Err(ConfigError::Invalid(format!("[[local.agents]] {why}")));
            if !valid_agent_id(id) {
                return bad(format!(
                    "#{}: id {id:?}: want letters, digits, '-' or '_'",
                    i + 1
                ));
            }
            if !seen.insert(id) {
                return bad(format!("id {id:?} appears twice"));
            }
            if !agent.disabled && agent.command.is_empty() {
                return bad(format!("{id}: command is empty"));
            }
            if !matches!(agent.translate.as_str(), "" | "codex" | "opencode") {
                return bad(format!(
                    "{id}: translate = {:?}: want \"\", \"codex\" or \"opencode\"",
                    agent.translate
                ));
            }
            for p in &agent.prompt {
                if !matches!(p.as_str(), "image" | "audio" | "embedded_context") {
                    return bad(format!(
                        "{id}: prompt {p:?}: want image, audio or embedded_context"
                    ));
                }
            }
        }
        Ok(())
    }

    /// The ping interval: `keepalive`, or 20s when it is empty or not a
    /// positive duration. A connection silent for three of them is dead.
    pub fn keepalive_interval(&self) -> Duration {
        duration::parse_positive(&self.keepalive).unwrap_or(Duration::from_secs(20))
    }
}

fn valid_agent_id(id: &str) -> bool {
    (1..=64).contains(&id.len())
        && id
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
}

/// Checks a server address before it is written: `https`, `http`, `wss` or
/// `ws`, a host and perhaps a port and path. Stricter than the Go client:
/// a login, query or fragment in the address is refused.
pub fn valid_server(text: &str) -> Result<(), ConfigError> {
    let bad = |why: &str| Err(ConfigError::Invalid(format!("server {text:?}: {why}")));
    let Some((scheme, rest)) = text.split_once("://") else {
        return bad("want an address such as https://sub2agent.example.com");
    };
    let scheme = scheme.to_ascii_lowercase();
    if !matches!(scheme.as_str(), "https" | "http" | "wss" | "ws") {
        return bad("want an https:// or wss:// address");
    }
    let odd = |c: char| c.is_whitespace() || c.is_control() || "@?#%\\\"<>".contains(c);
    if rest.contains(odd) {
        return bad("want only a host, a port and a path");
    }
    let authority = rest.split('/').next().unwrap_or("");
    let (host, port) = match authority.strip_prefix('[') {
        Some(v6) => match v6.split_once(']') {
            Some((host, port)) if host.parse::<std::net::Ipv6Addr>().is_ok() => (host, port),
            _ => return bad("not an IPv6 address"),
        },
        None => authority.split_at(authority.find(':').unwrap_or(authority.len())),
    };
    if host.is_empty() {
        return bad("no host");
    }
    let number = port.strip_prefix(':').unwrap_or("");
    let digits = number.bytes().all(|b| b.is_ascii_digit());
    if !port.is_empty() && (!digits || number.parse::<u16>().is_err()) {
        return bad("bad port");
    }
    Ok(())
}

/// Checks a keepalive setting before it is written: empty (the default) or a
/// positive Go duration such as "20s".
pub fn valid_keepalive(text: &str) -> Result<(), ConfigError> {
    if text.is_empty() || duration::parse_positive(text).is_some() {
        return Ok(());
    }
    Err(ConfigError::Invalid(format!(
        "keepalive = {text:?}: want a positive duration such as \"20s\""
    )))
}

#[cfg(test)]
mod tests {
    use super::valid_server;

    #[test]
    fn server_addresses_are_checked_before_they_are_written() {
        for good in [
            "https://sub2agent.example.com",
            "WSS://host:8443/v1/session",
            "ws://127.0.0.1:8443",
            "http://[::1]:80/",
        ] {
            assert!(valid_server(good).is_ok(), "{good}");
        }
        for bad in [
            "",
            "host",
            "ftp://host",
            "https://",
            "https:///path",
            "https://host:port",
            "https://host:99999",
            "https://host:",
            "https://user:pw@host",
            "https://a b",
            "https://host/\u{1b}[31m",
            "http://[::1",
            "http://[::1]x",
        ] {
            assert!(valid_server(bad).is_err(), "{bad}");
        }
    }
}
