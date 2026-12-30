//! The state of one conversation, as a pure function of what happened.
//!
//! The UI feeds every [`AgentEvent`] and user action in, executes the
//! returned [`Effect`]s on the connection, and draws [`Session::blocks`].
//! No terminal, clock or I/O here: equal inputs give equal states.
//!
//! Calling order the UI must keep:
//! - execute the effects of one call before making the next one;
//! - report [`Session::prompt_sent`] or [`Session::prompt_failed`] before
//!   applying another event, as the finish of an unreported prompt is ignored;
//! - for `session/load`, call [`Session::load_started`] before applying the
//!   replayed events.
//!
//! Text is kept exactly as the agent sent it; making it safe for a terminal
//! is the renderer's job.

mod activity;
mod ask;
mod content;
mod message;
mod session;
mod steps;
mod tools;

use acp_client::{PendingRequestId, schema as acp};

pub use activity::{Activity, Edited, Group, Run, Web};
pub use ask::{Answered, Asked, Outcome, announces, is_own_words, own_words, place};
pub use message::{Message, Queued, Shell, ShellState};
pub use session::Session;
pub use steps::{Step, StepState};

/// Stable for the life of the session; the UI keys its layout cache on it.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, PartialOrd, Ord)]
pub struct BlockId(pub u64);

#[derive(Debug, Clone, PartialEq)]
pub struct Block {
    pub id: BlockId,
    /// Grows with every change to the block, so (id, rev) names its content.
    pub rev: u64,
    pub kind: BlockKind,
}

#[derive(Debug, Clone, PartialEq)]
pub enum BlockKind {
    User(String),
    /// Agent Markdown; `open` while more text may still be appended.
    Agent {
        text: String,
        open: bool,
    },
    Thought {
        text: String,
        open: bool,
    },
    Tool(Box<ToolCall>),
    Shell(Box<Shell>),
    /// The checklist of one turn.
    Plan(Vec<Step>),
    /// A question the user answered that belongs to no shown call.
    Asked(Asked),
    Notice {
        level: NoticeLevel,
        text: String,
    },
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum NoticeLevel {
    Info,
    Warning,
    Error,
}

#[derive(Debug, Clone, PartialEq)]
pub struct ToolCall {
    pub id: String,
    /// The harness's own name of the tool, e.g. `Bash`.
    pub name: Option<String>,
    pub title: String,
    pub kind: acp::ToolKind,
    pub status: acp::ToolCallStatus,
    pub content: Vec<ToolContent>,
    /// Paths with an optional 1-based line.
    pub locations: Vec<(String, Option<u32>)>,
    pub raw_input: Option<serde_json::Value>,
    pub raw_output: Option<serde_json::Value>,
    /// Starts a subagent (Claude's Agent or Task tool); its result is this
    /// call's content.
    pub subagent: bool,
    /// The calls of the subagent this call started, in order.
    pub children: Vec<ToolCall>,
    /// What that subagent said between its calls.
    pub said: Vec<Said>,
    pub time: Time,
    /// The exit code, if the agent reported one apart from the output.
    pub exit_code: Option<i32>,
    /// If it failed, then because the user stopped it: see `stopped()`.
    pub stopped: bool,
    /// If it failed, then because the user refused it: see `rejected()`.
    pub rejected: bool,
    /// What the user answered to the question this call asked.
    pub asked: Option<Asked>,
}

/// A message of a subagent.
#[derive(Debug, Clone, PartialEq)]
pub struct Said {
    /// How many calls the subagent had made before.
    pub after: usize,
    pub text: String,
    pub(crate) message: Option<acp::MessageId>,
}

/// When a call ran, in the milliseconds of [`Session::set_time`]. Empty for
/// replayed history, which does not say.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct Time {
    pub started: Option<u64>,
    pub finished: Option<u64>,
    /// The duration the agent itself measured.
    pub measured: Option<u64>,
}

impl Time {
    /// Notes that the call is known, and maybe over, at this time.
    pub(crate) fn pass(&mut self, finished: bool, now: Option<u64>) {
        // One that is over when first seen says nothing about its time.
        if !finished && self.started.is_none() {
            self.started = now;
        } else if finished && self.finished.is_none() && self.started.is_some() {
            self.finished = now;
        }
    }

    /// How long the call took, or has been running.
    pub fn elapsed(&self, now: u64) -> Option<u64> {
        self.measured
            .or_else(|| Some(self.finished.unwrap_or(now).saturating_sub(self.started?)))
    }
}

impl ToolCall {
    /// A call of which nothing but the id is known.
    pub fn new(id: impl Into<String>) -> Self {
        Self {
            id: id.into(),
            name: None,
            title: "Tool call".to_string(),
            kind: acp::ToolKind::Other,
            status: acp::ToolCallStatus::Pending,
            content: Vec::new(),
            locations: Vec::new(),
            raw_input: None,
            raw_output: None,
            subagent: false,
            children: Vec::new(),
            said: Vec::new(),
            time: Time::default(),
            exit_code: None,
            stopped: false,
            rejected: false,
            asked: None,
        }
    }

    pub fn finished(&self) -> bool {
        tools::is_finished(self.status)
    }

    /// It did not finish because the user stopped it. The protocol has no
    /// status for that, so agents call it failed.
    pub fn stopped(&self) -> bool {
        self.stopped && self.status == acp::ToolCallStatus::Failed
    }

    /// It did not run because the user refused it, which agents call failed
    /// too.
    pub fn rejected(&self) -> bool {
        self.rejected && self.status == acp::ToolCallStatus::Failed
    }

    /// This call or one of its subagent's.
    pub fn find(&self, id: &str) -> Option<&ToolCall> {
        if self.id == id {
            return Some(self);
        }
        self.children.iter().find(|child| child.id == id)
    }
}

#[derive(Debug, Clone, PartialEq)]
pub enum ToolContent {
    Text(String),
    Diff {
        path: String,
        old: Option<String>,
        new: String,
    },
    /// Content this client cannot show, described in words.
    Other(String),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Phase {
    Idle,
    Running,
    /// `session/cancel` was sent; the turn has not ended yet.
    Cancelling,
    /// The agent is gone. Nothing can be sent any more.
    Exited,
}

/// A question the agent is waiting on, oldest first.
#[derive(Debug, Clone, PartialEq)]
pub enum Interaction {
    Permission {
        id: PendingRequestId,
        request: acp::RequestPermissionRequest,
    },
    Elicitation {
        id: PendingRequestId,
        request: acp::CreateElicitationRequest,
    },
}

/// What the UI must now do on the connection.
#[derive(Debug, Clone, PartialEq)]
pub enum Effect {
    /// Send `session/prompt`, then report [`Session::prompt_sent`] or
    /// [`Session::prompt_failed`].
    Prompt(Message),
    /// Run the user's command, then report [`Session::shell_finished`].
    Shell(String),
    Cancel,
    /// Put a message that was never sent back into the input box.
    Return(String),
    AnswerPermission {
        id: PendingRequestId,
        outcome: acp::RequestPermissionOutcome,
    },
    AnswerElicitation {
        id: PendingRequestId,
        response: acp::CreateElicitationResponse,
    },
}
