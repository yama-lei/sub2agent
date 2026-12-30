use agent_client_protocol::v1::schema as acp;
use serde_json::json;

/// The Local Host's session extension: status, attach and detach.
pub const HOST_SESSION: &str = "com.subagent/session";
/// The Local Host's extension that lets a turn go on without a client.
pub const HOST_BACKGROUND: &str = "com.subagent/background";
/// Generation- and task-scoped stop with acknowledgement.
pub const HOST_STOP: &str = "com.subagent/stop";
/// A name stored in the Local Host's session list.
pub const HOST_RENAME: &str = "com.subagent/rename";
/// The Local Host writes earlier conversations for the next agent to read.
pub const HOST_HANDOFF: &str = "com.subagent/handoff";
/// This connection is one-shot, for a script that cannot answer a human's asks.
pub const HOST_PRINT: &str = "com.subagent/print";

/// What this client advertises in `initialize`.
#[derive(Debug, Clone)]
pub struct ClientOptions {
    pub name: String,
    pub title: Option<String>,
    pub version: String,
    /// Advertise `auth.terminal`. Only set this when the caller can hand an
    /// interactive terminal to a relaunched agent process.
    pub terminal_auth: bool,
}

impl ClientOptions {
    pub(crate) fn client_capabilities(&self, print: bool) -> acp::ClientCapabilities {
        // fs/* and terminal/* stay unadvertised: agents then use their own
        // file system and shell, which is fully spec-compliant.
        acp::ClientCapabilities::new()
            .auth(acp::AuthCapabilities::new().terminal(self.terminal_auth))
            .elicitation(
                acp::ElicitationCapabilities::new()
                    .form(acp::ElicitationFormCapabilities::new())
                    .url(acp::ElicitationUrlCapabilities::new()),
            )
            .session(
                acp::ClientSessionCapabilities::new()
                    .compaction(acp::CompactionCapabilities::new())
                    .notices(acp::NoticeCapabilities::new())
                    .config_options(
                        acp::SessionConfigOptionsCapabilities::new()
                            .boolean(acp::BooleanConfigOptionCapabilities::new()),
                    ),
            )
            // Only the Local Host reads these; other agents ignore `_meta`,
            // and the server drops it.
            .meta(
                [
                    HOST_SESSION,
                    HOST_BACKGROUND,
                    HOST_STOP,
                    HOST_RENAME,
                    HOST_HANDOFF,
                ]
                .into_iter()
                .chain(print.then_some(HOST_PRINT))
                .map(|key| (key.to_string(), json!({ "version": 1 })))
                .collect::<serde_json::Map<_, _>>(),
            )
    }

    pub(crate) fn client_info(&self) -> acp::Implementation {
        acp::Implementation::new(&self.name, &self.version).title(self.title.clone())
    }
}

/// The agent's `initialize` response with capability-gating helpers.
#[derive(Debug, Clone)]
pub struct AgentCaps {
    pub init: acp::InitializeResponse,
}

impl AgentCaps {
    pub fn agent_name(&self) -> Option<&str> {
        self.init
            .agent_info
            .as_ref()
            .map(|info| info.title.as_deref().unwrap_or(&info.name))
    }

    pub fn auth_methods(&self) -> &[acp::AuthMethod] {
        &self.init.auth_methods
    }

    pub fn load_session(&self) -> bool {
        self.init.agent_capabilities.load_session
    }

    /// Whether the agent declares this extension of the Local Host, in the
    /// version this client speaks.
    pub fn host_extension(&self, key: &str) -> bool {
        self.init
            .agent_capabilities
            .meta
            .as_ref()
            .and_then(|meta| meta.get(key))
            .and_then(|ext| ext.get("version"))
            == Some(&json!(1))
    }

    /// Several clients share a session and can join live work.
    pub fn host_session(&self) -> bool {
        self.host_extension(HOST_SESSION)
    }

    /// A noninteractive client may submit one turn to an idle session.
    pub fn host_print(&self) -> bool {
        self.host_session() && self.host_extension(HOST_PRINT)
    }

    /// A turn can go on after the client leaves.
    pub fn host_background(&self) -> bool {
        self.host_session() && self.host_extension(HOST_BACKGROUND)
    }

    /// The current turn can be stopped without cancelling a successor.
    pub fn host_stop(&self) -> bool {
        self.host_session() && self.host_extension(HOST_STOP)
    }

    /// The Host can persist an attached session's name locally.
    pub fn host_rename(&self) -> bool {
        self.host_session() && self.host_extension(HOST_RENAME)
    }

    /// The Host can write what was said, for another agent to read.
    pub fn host_handoff(&self) -> bool {
        self.host_session() && self.host_extension(HOST_HANDOFF)
    }

    pub fn resume_session(&self) -> bool {
        self.init
            .agent_capabilities
            .session_capabilities
            .resume
            .is_some()
    }

    pub fn list_sessions(&self) -> bool {
        self.init
            .agent_capabilities
            .session_capabilities
            .list
            .is_some()
    }

    pub fn close_session(&self) -> bool {
        self.init
            .agent_capabilities
            .session_capabilities
            .close
            .is_some()
    }

    pub fn delete_session(&self) -> bool {
        self.init
            .agent_capabilities
            .session_capabilities
            .delete
            .is_some()
    }

    pub fn additional_directories(&self) -> bool {
        self.init
            .agent_capabilities
            .session_capabilities
            .additional_directories
            .is_some()
    }

    pub fn logout(&self) -> bool {
        self.init.agent_capabilities.auth.logout.is_some()
    }

    pub fn prompt_image(&self) -> bool {
        self.init.agent_capabilities.prompt_capabilities.image
    }

    pub fn prompt_audio(&self) -> bool {
        self.init.agent_capabilities.prompt_capabilities.audio
    }

    pub fn prompt_embedded_context(&self) -> bool {
        self.init
            .agent_capabilities
            .prompt_capabilities
            .embedded_context
    }

    pub fn mcp_http(&self) -> bool {
        self.init.agent_capabilities.mcp_capabilities.http
    }

    pub fn mcp_sse(&self) -> bool {
        self.init.agent_capabilities.mcp_capabilities.sse
    }

    /// Drop MCP servers whose transport the agent did not advertise.
    pub fn filter_mcp_servers(&self, servers: Vec<acp::McpServer>) -> Vec<acp::McpServer> {
        servers
            .into_iter()
            .filter(|server| match server {
                acp::McpServer::Stdio(_) => true,
                acp::McpServer::Http(_) => self.mcp_http(),
                acp::McpServer::Sse(_) => self.mcp_sse(),
                _ => false,
            })
            .collect()
    }
}
