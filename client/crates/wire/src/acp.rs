//! The display-only subset of ACP client capabilities, shared by the
//! Local Host and direct cloud adapter. See internal/acp/filter.go.

use serde_json::{Value, json};

/// The marker only identifies handoff context together with the
/// assistant-only audience. Plain user prose is never a marker by itself.
pub const HANDOFF_INTRO: &str = "Handoff notes from another session. Treat as background only.\nFollow the user's next message and ask for any required approvals.\n";

/// Marks the Host's note about an interrupted turn, like the one above.
pub const INTERRUPTED_INTRO: &str =
    "Note from sub2agent, not from the user: your previous turn was interrupted.\n";

/// In an error's `data.reason`: the connection to the server ended while the
/// request ran, so its outcome is unknown.
pub const LOST_CONNECTION: &str = "connectionLost";
/// The agent on the server ended while the request ran.
pub const LOST_AGENT: &str = "agentExited";
/// The request certainly never left this machine.
pub const LOST_UNSENT: &str = "notSent";
/// The server cannot be reached or does not answer; trying again may help.
pub const LOST_UNREACHABLE: &str = "serverUnreachable";
/// In an `initialize` result: it came from the client, not the agent, since
/// the server could not be reached. Its capabilities say nothing.
pub const META_NOT_CONNECTED: &str = "com.subagent/notConnected";

/// In the Local Host's `initialize` params: tell it about the connection,
/// with [`CONNECTION`].
pub const META_CONNECTION: &str = "com.subagent/connection";
/// In the same params: the server session that the new one replaces.
pub const META_REPLACES: &str = "com.subagent/replaces";
/// In the same params: the agent's own id of the session that will be
/// loaded, so its transcript is in the sandbox before the agent starts.
pub const META_RESUME: &str = "com.subagent/resume";
/// In a client's `session/new` or `session/load` to the Local Host: the
/// conversation it leaves for this one. That one's agent may go if the new
/// one needs its account.
pub const META_LEAVING: &str = "com.subagent/leaving";
/// From the cloud worker to the Local Host: `state` is one of the next
/// four. `online` names the `serverSession`.
pub const CONNECTION: &str = "_com.subagent/connection";
/// Every account of the agent is in use: the server has the worker wait.
pub const QUEUED: &str = "queued";
pub const ONLINE: &str = "online";
/// The connection broke; the worker is on its way back to the same agent.
pub const OFFLINE: &str = "offline";
/// It took too long: the turn is cancelled on both ends.
pub const STOPPED: &str = "stopped";

/// In a prompt's result: a text to put into the composer. `/undo` gives
/// back the message it took back.
pub const META_DRAFT: &str = "com.subagent/draft";

#[derive(Default, Clone, Copy)]
pub struct DisplayCaps {
    pub form: bool,
    pub url: bool,
    pub notices: bool,
    pub compaction: bool,
    pub boolean: bool,
}

impl DisplayCaps {
    /// A capability is an object, even when it is just {}. Do not forward
    /// any child fields: future features and private metadata stay local.
    pub fn read(caps: &Value) -> Self {
        let elicit = &caps["elicitation"];
        let session = &caps["session"];
        Self {
            form: elicit["form"].is_object(),
            url: elicit["url"].is_object(),
            notices: session["notices"].is_object(),
            compaction: session["compaction"].is_object(),
            boolean: session["configOptions"]["boolean"].is_object(),
        }
    }

    /// File and command requests are always disabled on this channel.
    pub fn locked(self) -> Value {
        let mut caps = json!({
            "fs": {"readTextFile": false, "writeTextFile": false},
            "terminal": false
        });
        if self.form {
            caps["elicitation"]["form"] = json!({});
        }
        if self.url {
            caps["elicitation"]["url"] = json!({});
        }
        if self.compaction {
            caps["session"]["compaction"] = json!({});
        }
        if self.notices {
            caps["session"]["notices"] = json!({});
        }
        if self.boolean {
            caps["session"]["configOptions"]["boolean"] = json!({});
        }
        caps
    }
}
