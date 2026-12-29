//! The cloud provider for the Rust Local Host. The same executable's direct
//! ACP adapter owns a WSS connection, the local policy gate and MCP tools.
//! Its pipes belong to the Host so they outlive a terminal. Neither agent
//! discovery nor opening the network runs while the Host holds its lock.

use std::path::Path;

use sha2::{Digest as _, Sha256};
use sub_wire::Secret;
use sub_wire::config::ClientConfig;
use sub_wire::proto::valid_agent_name;

use crate::agents::{Agent, PromptCaps};
use crate::runtime::{Link, Log, Runtime, Sink};
use crate::source::Source;

pub const PREFIX: &str = "cloud:";
pub const WORKER_SCOPE: &str = "SUB2AGENT_HOST_CLOUD_SCOPE";

/// Local index partition, never authentication. A new key or server must
/// not join even a still-running session of the previous sign-in. No token
/// is persisted in a session row, passed on argv or sent to an agent.
pub fn scope(cfg: &ClientConfig) -> Option<String> {
    let server = cfg.server.trim();
    if server.is_empty() || cfg.token.expose().trim().is_empty() {
        return None;
    }
    let mut digest = Sha256::new();
    digest.update(b"sub2agent-host-cloud-v1");
    digest.update((server.len() as u64).to_be_bytes());
    digest.update(server);
    digest.update(cfg.token.expose());
    let sum: String = digest
        .finalize()
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect();
    Some(format!("{PREFIX}{sum}"))
}

/// Remote agent names come from the server, never a local command.
pub struct Cloud {
    exe: String,
    config: String,
}

impl Cloud {
    pub fn new(exe: &Path, config: &Path) -> Result<Self, &'static str> {
        fn absolute(path: &Path) -> Result<String, &'static str> {
            if !path.is_absolute() {
                return Err("the cloud worker needs absolute executable and config paths");
            }
            Ok(path.to_str().ok_or("path must be valid Unicode")?.into())
        }
        Ok(Self {
            exe: absolute(exe)?,
            config: absolute(config)?,
        })
    }
}

impl Source for Cloud {
    fn name(&self) -> &str {
        "cloud"
    }

    fn agents(&self, _: &ClientConfig) -> Vec<Agent> {
        // /v1/me is queried by the UI asynchronously. No server-dependent
        // list is cached across identity changes. The gateway checks the
        // agent's availability and the user's authorization on each dial.
        Vec::new()
    }

    fn resolve(&self, cfg: &ClientConfig, id: &str) -> Option<Agent> {
        let name = id.strip_prefix(PREFIX)?;
        valid_agent_name(name).ok()?;
        let source = scope(cfg)?;
        let prompt = PromptCaps {
            image: matches!(name, "claude" | "codex" | "agy" | "pi" | "omp" | "opencode"),
            embedded_context: matches!(name, "codex" | "claude" | "agy"),
            audio: false,
        };
        Some(Agent {
            id: id.into(),
            name: name.into(),
            source,
            harness: name.into(),
            command: Vec::new(),
            env: Default::default(),
            translate: String::new(),
            prompt,
            available: true,
            reason: String::new(),
        })
    }

    fn start(
        &self,
        agent: &Agent,
        workspace: &str,
        version: &str,
        log: Log,
        sink: Sink,
    ) -> Result<Box<dyn Link>, String> {
        let name = agent
            .id
            .strip_prefix(PREFIX)
            .ok_or("missing cloud agent name")?;
        valid_agent_name(name).map_err(|e| e.to_string())?;
        // Build the command locally. No argv, environment or MCP server
        // supplied by the cloud can select or replace the local worker.
        let mut worker = agent.clone();
        worker.command = vec![
            self.exe.clone(),
            "acp".into(),
            name.into(),
            "--config".into(),
            self.config.clone(),
            "--cwd".into(),
            workspace.into(),
        ];
        worker.env = [(WORKER_SCOPE.into(), Secret::new(&agent.source))].into();
        Ok(Box::new(Runtime::start(
            &worker, workspace, version, log, sink,
        )?))
    }
}
