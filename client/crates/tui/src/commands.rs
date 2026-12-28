//! The commands of this program. A new one is a line in [`OWN`] and an arm
//! where [`Run`] is carried out.

use acp_client::AgentCaps;
use sub_core::Session;

/// What decides which commands there are.
#[derive(Clone, Copy, Default)]
pub struct Known<'a> {
    pub session: Option<&'a Session>,
    pub caps: Option<&'a AgentCaps>,
    /// Other agents are configured.
    pub agents: bool,
    pub handoff: bool,
    pub managed: bool,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Run {
    Clear,
    Resume,
    Copy,
    Export,
    Diff,
    Status,
    Context,
    Help,
    Theme,
    Agent,
    Handoff,
    Vim,
    Attach,
    Background,
    Rename,
    Login,
    Logout,
    AddDir,
    Settings,
    Account,
    Exit,
}

pub struct Own {
    pub name: &'static str,
    /// Found when typed in full, but not listed.
    pub aliases: &'static [&'static str],
    pub about: &'static str,
    /// Shown after the name if it takes input.
    pub input: Option<&'static str>,
    pub run: Run,
    /// Whether it can work with this agent; else it is hidden.
    pub works: fn(&Known<'_>) -> bool,
    /// Listed before the agent's commands, not after them.
    pub first: bool,
    /// An agent's own command of the same name is used instead.
    pub yields: bool,
}

const PLAIN: Own = Own {
    name: "",
    aliases: &[],
    about: "",
    input: None,
    run: Run::Exit,
    works: |_| true,
    first: false,
    yields: false,
};

/// In the order of the list.
pub const OWN: &[Own] = &[
    Own {
        name: "settings",
        about: "sub2agent: server, key, policy, sync",
        run: Run::Settings,
        first: true,
        ..PLAIN
    },
    Own {
        name: "account",
        aliases: &["usage", "cost"],
        about: "sub2agent: agents, quota and usage",
        run: Run::Account,
        first: true,
        ..PLAIN
    },
    Own {
        name: "vim",
        about: "Switch vim keys on or off",
        run: Run::Vim,
        first: true,
        ..PLAIN
    },
    Own {
        name: "resume",
        aliases: &["continue", "sessions"],
        about: "Go on with an earlier conversation",
        input: Some("[search]"),
        run: Run::Resume,
        works: |known| known.managed || known.caps.is_some_and(can_choose),
        ..PLAIN
    },
    Own {
        name: "background",
        aliases: &["bg"],
        about: "Keep this turn running and return to the agent picker",
        run: Run::Background,
        works: |known| known.caps.is_some_and(AgentCaps::host_background),
        ..PLAIN
    },
    Own {
        name: "rename",
        input: Some("<title>"),
        about: "Rename this conversation in the Host",
        run: Run::Rename,
        works: |known| known.caps.is_some_and(AgentCaps::host_rename),
        ..PLAIN
    },
    Own {
        name: "attach",
        aliases: &["tasks"],
        about: "Join live work in this folder",
        run: Run::Attach,
        works: |known| {
            known.managed
                || known
                    .caps
                    .is_some_and(|caps| caps.host_session() && caps.list_sessions())
        },
        ..PLAIN
    },
    Own {
        name: "clear",
        aliases: &["new"],
        about: "Start a new conversation",
        run: Run::Clear,
        ..PLAIN
    },
    Own {
        name: "copy",
        about: "Copy a reply or its code (1 is the newest)",
        input: Some("[N]"),
        run: Run::Copy,
        ..PLAIN
    },
    Own {
        name: "export",
        about: "Copy or save the conversation as Markdown",
        input: Some("[file]"),
        run: Run::Export,
        ..PLAIN
    },
    Own {
        name: "diff",
        about: "Show what changed in the git working tree",
        run: Run::Diff,
        ..PLAIN
    },
    Own {
        name: "add-dir",
        about: "Let the agent work in one more folder",
        input: Some("<path>"),
        run: Run::AddDir,
        works: |known| known.caps.is_some_and(AgentCaps::additional_directories),
        ..PLAIN
    },
    Own {
        name: "context",
        about: "How full the agent's context is",
        run: Run::Context,
        yields: true,
        ..PLAIN
    },
    Own {
        name: "status",
        about: "Version, agent, folder and settings",
        run: Run::Status,
        ..PLAIN
    },
    Own {
        name: "agent",
        about: "Switch to another configured agent",
        run: Run::Agent,
        works: |known| known.agents,
        ..PLAIN
    },
    Own {
        name: "handoff",
        about: "Preview notes for another agent",
        run: Run::Handoff,
        works: |known| {
            known.handoff
                && known.session.is_some_and(|s| {
                    s.blocks()
                        .iter()
                        .any(|b| matches!(b.kind, sub_core::BlockKind::User(_)))
                })
        },
        ..PLAIN
    },
    Own {
        name: "theme",
        aliases: &["themes"],
        about: "Dark, light or no colour",
        run: Run::Theme,
        ..PLAIN
    },
    Own {
        name: "login",
        about: "Log in to the agent",
        run: Run::Login,
        works: |known| known.caps.is_some_and(can_log_in),
        ..PLAIN
    },
    Own {
        name: "logout",
        about: "Log out of the agent",
        run: Run::Logout,
        works: |known| known.caps.is_some_and(AgentCaps::logout),
        ..PLAIN
    },
    Own {
        name: "help",
        about: "Commands and keys",
        run: Run::Help,
        yields: true,
        ..PLAIN
    },
    Own {
        name: "exit",
        aliases: &["quit"],
        about: "Quit",
        run: Run::Exit,
        ..PLAIN
    },
];

pub fn can_reopen(caps: &AgentCaps) -> bool {
    caps.load_session() || caps.resume_session()
}

/// Only methods that the agent carries out itself can be used here.
fn can_log_in(caps: &AgentCaps) -> bool {
    caps.auth_methods()
        .iter()
        .any(|method| matches!(method, acp_client::schema::AuthMethod::Agent(_)))
}

fn can_choose(caps: &AgentCaps) -> bool {
    caps.list_sessions() && can_reopen(caps)
}

impl Known<'_> {
    /// The agent's own command of this name.
    pub fn offers(&self, name: &str) -> bool {
        self.session
            .is_some_and(|s| s.commands().iter().any(|command| command.name == name))
    }

    /// Our commands that can be used now.
    pub fn own(&self) -> impl Iterator<Item = &'static Own> {
        OWN.iter()
            .filter(|own| (own.works)(self) && !(own.yields && self.offers(own.name)))
    }

    /// Our command behind a typed name, also by an alias the agent does not
    /// use itself.
    pub fn find(&self, name: &str) -> Option<&'static Own> {
        self.own().find(|own| own.name == name).or_else(|| {
            self.own()
                .find(|own| own.aliases.contains(&name) && !self.offers(name))
        })
    }
}
