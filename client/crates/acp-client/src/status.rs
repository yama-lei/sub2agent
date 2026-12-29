//! Local Host session state travels in the ordered ACP event stream. A
//! replaying client can tell whether it joined a running turn even though
//! the final prompt response belongs to another connection.

use agent_client_protocol::v1::schema::SessionId;
use agent_client_protocol::{Error, JsonRpcMessage, JsonRpcNotification, UntypedMessage};
use serde::{Deserialize, Serialize};

const STATUS_CHANGED: &str = "_com.subagent/session/status_changed";

/// A snapshot for one Host session. Task and generation must both match
/// when the caller requests background continuation or an explicit stop.
#[derive(Clone, Debug, Deserialize, Serialize, Eq, PartialEq)]
#[serde(rename_all = "camelCase")]
pub struct HostStatus {
    pub session_id: SessionId,
    pub runtime: String,
    pub activity: String,
    pub generation: Option<String>,
    pub active_task_id: Option<String>,
    pub attachments: usize,
    pub background: bool,
    #[serde(default)]
    pub queued: usize,
    pub last_outcome: Option<String>,
    /// How the agent was lost, while the session is interrupted.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub interruption: Option<String>,
    /// Why a message still waits for the agent to come back.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub waiting: Option<String>,
    /// Set while the cloud agent runs on without a connection to it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub connection: Option<String>,
}

impl HostStatus {
    /// The agent is gone and the next message brings it back.
    pub fn lost(&self) -> bool {
        matches!(self.runtime.as_str(), "interrupted" | "recovering")
    }

    /// Includes a running turn waiting for permission or another answer.
    pub fn running(&self) -> bool {
        self.runtime == "live"
            && self.active_task_id.is_some()
            && matches!(self.activity.as_str(), "running" | "waiting")
    }
}

impl JsonRpcMessage for HostStatus {
    fn matches_method(method: &str) -> bool {
        method == STATUS_CHANGED
    }

    fn method(&self) -> &str {
        STATUS_CHANGED
    }

    fn to_untyped_message(&self) -> Result<UntypedMessage, Error> {
        UntypedMessage::new(STATUS_CHANGED, self)
    }

    fn parse_message(method: &str, params: &serde_json::Value) -> Result<Self, Error> {
        if !Self::matches_method(method) {
            return Err(Error::method_not_found());
        }
        agent_client_protocol::util::json_cast_params(params)
    }
}

impl JsonRpcNotification for HostStatus {}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn waiting_for_approval_counts_as_running_until_the_turn_ends() {
        let status = json!({
            "sessionId":"s1", "generation":"g1", "runtime":"live", "activity":"waiting",
            "activeTaskId":"t1", "attachments":1, "background":false,
            "pendingInteractions":["h1"], "queued":2,
        });
        let snapshot = HostStatus::parse_message(STATUS_CHANGED, &status).unwrap();
        assert!(snapshot.running());
        assert_eq!(snapshot.queued, 2);
        assert!(HostStatus::parse_message("session/update", &status).is_err());
        let ended = json!({
            "sessionId":"s1","runtime":"unloaded","activity":"idle",
            "attachments":0,"background":false,"lastOutcome":"interrupted"
        });
        assert!(
            !HostStatus::parse_message(STATUS_CHANGED, &ended)
                .unwrap()
                .running()
        );
    }
}
