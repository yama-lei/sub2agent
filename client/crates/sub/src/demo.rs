//! `sub demo`: the interface with a scripted agent, for someone who has set
//! nothing up yet. It reads and changes nothing.

use acp_client::AgentCommand;
use anyhow::Context as _;

pub fn agent() -> anyhow::Result<AgentCommand> {
    let exe = sub_wire::program::own()?;
    let exe = exe.to_str().context("executable path must be UTF-8")?;
    Ok(AgentCommand {
        command: exe.into(),
        args: vec!["demo-agent".into()],
        ..AgentCommand::default()
    })
}

pub async fn serve() -> anyhow::Result<()> {
    sub_mock_agent::serve_scenario(include_str!("demo.json")).await
}
