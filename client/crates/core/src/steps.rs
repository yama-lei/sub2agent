//! The checklist an agent keeps while it works.

use acp_client::schema as acp;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Step {
    pub text: String,
    pub state: StepState,
}

/// More than an ACP plan knows: some agents also skip steps or fail them.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum StepState {
    Pending,
    Active,
    Done,
    Skipped,
    Failed,
    /// The turn was cut short while it was worked on.
    Stopped,
}

impl Step {
    /// Nothing more will happen to it.
    pub fn over(&self) -> bool {
        matches!(
            self.state,
            StepState::Done | StepState::Skipped | StepState::Failed | StepState::Stopped
        )
    }
}

impl From<acp::PlanEntry> for Step {
    fn from(entry: acp::PlanEntry) -> Self {
        Self {
            text: entry.content,
            state: match entry.status {
                acp::PlanEntryStatus::Completed => StepState::Done,
                acp::PlanEntryStatus::InProgress => StepState::Active,
                _ => StepState::Pending,
            },
        }
    }
}
