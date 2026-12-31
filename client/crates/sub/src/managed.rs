//! Shortcuts into the authenticated, directory-scoped Local Host index.
//! Use the same relay as the UI. No session is created just to list it.

use std::io::Write;
use std::path::Path;

use acp_client::{AgentCommand, AgentConnection, ClientOptions, schema as acp};
use anyhow::{Context, bail};
use clap::Args;
use sub_tui::{Start, sessions};
use sub_wire::config;

use crate::{Turn, print};

#[derive(Args, Default)]
pub struct Ui {
    /// Start a cloud agent by name, or a local agent as local:<name>
    #[arg(long, value_name = "NAME")]
    pub agent: Option<String>,
    #[command(flatten)]
    pub project: Project,
    #[command(flatten)]
    pub turn: Turn,
}

impl Ui {
    pub fn resume(project: Project, id: Option<String>) -> Self {
        Self {
            project,
            turn: Turn {
                resume: Some(id),
                ..Turn::default()
            },
            ..Self::default()
        }
    }
}

#[derive(Args, Default)]
pub struct Project {
    /// Local project directory
    #[arg(long, short = 'C')]
    pub cwd: Option<std::path::PathBuf>,
    /// Path to config.toml
    #[arg(long)]
    pub config: Option<std::path::PathBuf>,
}

impl Project {
    fn folder(&self) -> anyhow::Result<std::path::PathBuf> {
        let cwd = match &self.cwd {
            Some(dir) => std::path::absolute(dir)?,
            None => std::env::current_dir()?,
        };
        // The Host returns this exact spelling in session/list. Comparing
        // it to an uncleaned -C path would hide the matching sessions.
        let path = cwd.to_str().context("workspace path must be UTF-8")?;
        sub_host::workspace::workspace(path)
            .map(Into::into)
            .map_err(anyhow::Error::msg)
    }
}

/// Keep the UI, Host, editor relay and settings panel on the same config.
/// A child receives the override before tokio starts. No process-wide
/// environment changes while the UI is running.
fn with_config(ui: &Project) -> anyhow::Result<()> {
    if let Some(path) = &ui.config {
        let config = std::path::absolute(path)?;
        if config::default_client_path().as_deref().ok() != Some(config.as_path()) {
            let mut child = std::process::Command::new(sub_wire::program::own()?);
            child
                .args(std::env::args_os().skip(1))
                .env("SUB2AGENT_CONFIG", config)
                .env("SUB2AGENT_PROG", crate::cloud::prog());
            #[cfg(unix)]
            return Err(std::os::unix::process::CommandExt::exec(&mut child).into());
            #[cfg(not(unix))]
            std::process::exit(child.status()?.code().unwrap_or(1));
        }
    }
    Ok(())
}

pub fn relay(name: &str) -> anyhow::Result<AgentCommand> {
    let path = std::path::absolute(config::default_client_path()?)?;
    let exe = sub_wire::program::own()?;
    let mut args = vec!["acp".into(), name.to_string()];
    if name.is_empty() {
        args = vec!["host-relay".into()];
    }
    args.extend([
        "--config".into(),
        path.to_str().context("config path must be UTF-8")?.into(),
    ]);
    Ok(AgentCommand {
        command: exe
            .to_str()
            .context("executable path must be UTF-8")?
            .into(),
        args,
        ..AgentCommand::default()
    })
}

fn qualify(name: &str) -> anyhow::Result<String> {
    if let Some(local) = name.strip_prefix("local:") {
        anyhow::ensure!(
            !local.is_empty()
                && local.len() <= 64
                && local
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || b"-_".contains(&b)),
            "Invalid local agent name"
        );
        return Ok(name.to_owned());
    }
    let cloud = name.strip_prefix("cloud:").unwrap_or(name);
    sub_wire::proto::valid_agent_name(cloud)?;
    Ok(format!("cloud:{cloud}"))
}

async fn list(cwd: &Path, name: &str) -> anyhow::Result<Vec<acp::SessionInfo>> {
    let options = ClientOptions {
        name: "sub".into(),
        title: Some("sub".into()),
        version: sub_host::VERSION.into(),
        terminal_auth: false,
    };
    let (connection, _events) = AgentConnection::connect(relay(name)?, &options).await?;
    let result = sessions::list(&connection, cwd.into()).await;
    connection.shutdown().await;
    Ok(result?)
}

pub async fn show(project: Project, json: bool) -> anyhow::Result<()> {
    with_config(&project)?;
    let rows = list(&project.folder()?, "").await?;
    if json {
        let summaries: Vec<_> = rows
            .iter()
            .map(|info| {
                serde_json::json!({
                    "session_id": info.session_id,
                    "agent": sessions::agent_id(info),
                    "title": info.title,
                    "updated_at": info.updated_at,
                    "status": sessions::state_label(info),
                    "live": sessions::generation(info).is_some(),
                    "background": sessions::background(info),
                    "native": sessions::native(info),
                    "open_elsewhere": sessions::open_elsewhere(info),
                })
            })
            .collect();
        writeln!(
            std::io::stdout().lock(),
            "{}",
            serde_json::to_string(&summaries)?
        )?;
        return Ok(());
    }
    if rows.is_empty() {
        eprintln!("No conversations in this folder");
    }
    let mut out = std::io::stdout().lock();
    for info in rows {
        let text = |s: &str| sub_render::sanitize(s).replace(['\n', '\r', '\t'], " ");
        let status = sessions::state(&info);
        writeln!(
            out,
            "{}\t{}\t{}\t{}",
            text(&info.session_id.to_string()),
            text(sessions::agent_id(&info).unwrap_or("?")),
            text(&status),
            text(info.title.as_deref().unwrap_or("Untitled"))
        )?;
    }
    Ok(())
}

/// Contact only the existing Host of the selected configuration.
pub async fn stop(project: Project, id: String) -> anyhow::Result<()> {
    use sub_host::client::{HostClient, Target};
    let config = std::path::absolute(crate::local::config_path(project.config.clone())?)?;
    let target = Target::Local {
        paths: sub_host::paths::Paths::for_config(&config)?,
        config,
        exe: None,
    };
    let cwd = project.folder()?;
    let discarded =
        tokio::task::spawn_blocking(move || HostClient::open(&target, "")?.stop_turn(&cwd, &id))
            .await??;
    writeln!(
        std::io::stdout().lock(),
        "Stopping the current turn. Queued messages discarded: {discarded}"
    )?;
    Ok(())
}

/// A bare -r or a completed switch never needs to create a blank session.
/// Resolve the agent before starting the editor adapter, so the capabilities
/// and /new's default both belong to the selected conversation.
pub async fn open(ui: Ui, attach: bool) -> anyhow::Result<()> {
    with_config(&ui.project)?;
    let path = std::path::absolute(config::default_client_path()?)?;
    let cfg = config::load_client(&path)?;
    let cwd = ui.project.folder()?;
    let mut name = ui.agent.as_deref().map(qualify).transpose()?;
    let mut start = ui.turn.start();
    if matches!(&start, Start::Continue | Start::Resume(Some(_)))
        || (ui.turn.print.is_some() && start == Start::Resume(None))
    {
        let rows = list(&cwd, name.as_deref().unwrap_or("")).await?;
        let requested = ui.turn.resume.as_ref().and_then(|id| id.as_deref());
        let found = match requested {
            Some(id) if attach => rows.iter().find(|row| row.session_id.0.as_ref() == id),
            Some(id) => sessions::find(&rows, id),
            // One made elsewhere may be running in the next terminal.
            None => {
                let mut own = rows.iter().filter(|row| !sessions::native(row));
                own.clone()
                    .find(|row| row.title.is_some() || sessions::has_turn(row))
                    .or(own.next())
            }
        };
        if let Some(info) = found {
            if attach && sessions::generation(info).is_none() {
                bail!("This conversation is no longer live. Use resume to reopen its history.");
            }
            name = Some(qualify(
                sessions::agent_id(info).context("Missing session agent")?,
            )?);
            start = Start::Reopen(Box::new(info.clone()));
        } else if attach || ui.turn.print.is_some() {
            bail!("No matching conversation in this folder");
        } else if ui.turn.r#continue {
            start = Start::New;
        }
    }
    if let Some(prompt) = ui.turn.print {
        let name = match name {
            Some(name) => name,
            None => qualify(&cfg.default_agent)?,
        };
        if name.starts_with(sub_host::cloud::PREFIX) && sub_host::cloud::scope(&cfg).is_none() {
            let error = crate::doctor::not_connected(&cfg);
            std::process::exit(print::not_ready(ui.turn.output_format, &error));
        }
        let resume = match start {
            Start::Reopen(info) => Some(Some(info.session_id.to_string())),
            _ => None,
        };
        let code = print::run(print::Print {
            managed: true,
            agent: relay(&name)?,
            cwd,
            prompt,
            format: ui.turn.output_format,
            resume,
        })
        .await;
        std::process::exit(code);
    }
    let agent = match name {
        Some(name) => relay(&name)?,
        None if start == Start::New => AgentCommand::default(),
        None => relay("")?,
    };
    crate::open(agent, start, cwd, ui.project.config.map(|_| path)).await
}
