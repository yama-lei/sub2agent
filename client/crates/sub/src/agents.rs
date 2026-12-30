//! The agent picker launches local and cloud adapters through the Local Host.

use std::path::Path;
use std::sync::Arc;

use acp_client::AgentCommand;
use sub_host::agents::{Look, local_agents};
use sub_tui::{AgentChoice, Agents, CloudCommand};

/// Nothing without a config file that loads.
pub fn choices(config: &Path) -> Agents {
    let (Ok(cfg), Ok(exe), Ok(config)) = (
        sub_wire::config::load_client(config),
        sub_wire::program::own(),
        std::path::absolute(config),
    ) else {
        return Agents::default();
    };
    let (exe, config) = (
        exe.to_string_lossy().into_owned(),
        config.to_string_lossy().into_owned(),
    );
    let command = move |id: &str| AgentCommand {
        command: exe.clone(),
        args: vec!["acp".into(), id.into(), "--config".into(), config.clone()],
        ..AgentCommand::default()
    };
    let look: Look = Arc::new(sub_host::look::look_path);
    let (local, missing) = local_agents(&cfg.local, &look)
        .into_iter()
        .map(|agent| AgentChoice {
            command: command(&agent.id),
            id: agent.id,
            name: agent.name,
            cloud: false,
            unavailable: (!agent.available).then_some(agent.reason),
        })
        .partition(|choice: &AgentChoice| choice.unavailable.is_none());
    let cloud: CloudCommand = Arc::new(move |id| command(&format!("cloud:{id}")));
    let server = !cfg.server.trim().is_empty() && !cfg.token.is_empty();
    Agents::new(local, Some(cloud), server, cfg.default_agent)
        .with_missing(missing)
        .with_demo(crate::demo::agent().ok())
}
