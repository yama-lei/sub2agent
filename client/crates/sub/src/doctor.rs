//! `sub doctor`: what works on this machine, and how to get what does not.

use std::io::Write;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

use sub_host::agents::{Agent, Look, local_agents};
use sub_host::ipc::{self, IpcError};
use sub_host::paths::Paths;
use sub_wire::config::{self, ClientConfig};

use crate::cloud::prog;

fn local(cfg: &ClientConfig) -> Vec<Agent> {
    let look: Look = Arc::new(sub_host::look::look_path);
    local_agents(&cfg.local, &look)
}

fn how_to_connect() -> String {
    format!("{} login (paste the login string from your portal)", prog())
}

/// What to do about a cloud agent asked for without a server or key.
pub fn not_connected(cfg: &ClientConfig) -> String {
    let mut text = format!(
        "No server is set up for cloud agents. Connect with: {}",
        how_to_connect()
    );
    if let Some(agent) = local(cfg).iter().find(|agent| agent.available) {
        text.push_str(&format!(
            "\nOr use an agent of this machine: --agent {}",
            agent.id
        ));
    }
    text
}

/// The marks also tell the kinds apart without colour.
#[derive(Clone, Copy)]
enum Mark {
    Ok,
    /// Fine to go without.
    Note,
    Bad,
}

fn line(mark: Mark, what: &str, text: &str) {
    let mark = match mark {
        Mark::Ok => "ok  ",
        Mark::Note => "-   ",
        Mark::Bad => "FAIL",
    };
    let text = sub_render::sanitize(text).replace('\n', " ");
    // The reader may be gone; `println!` would panic then.
    let _ = writeln!(std::io::stdout(), "{mark}  {what:<12} {text}");
}

/// Returns the exit code: 0 when an agent can start and nothing is broken.
pub async fn run(given: Option<PathBuf>) -> anyhow::Result<i32> {
    let path = std::path::absolute(crate::local::config_path(given)?)?;
    line(Mark::Ok, "version", sub_host::VERSION);
    let cfg = match config::load_client(&path) {
        Ok(cfg) => cfg,
        Err(error) => {
            line(Mark::Bad, "config", &error.to_string());
            return Ok(1);
        }
    };
    let place = path.display();
    if path.exists() {
        line(Mark::Ok, "config", &place.to_string());
    } else {
        line(
            Mark::Ok,
            "config",
            &format!("{place} (not made yet, defaults)"),
        );
    }

    let mut broken = false;
    let mut start = None;
    if sub_host::cloud::scope(&cfg).is_none() {
        let text = format!("not connected; to use cloud agents: {}", how_to_connect());
        line(Mark::Note, "server", &text);
    } else {
        match sub_remote::account::fetch_me(&cfg.server, &cfg.token).await {
            Ok(me) => {
                line(Mark::Ok, "server", &format!("{}, key valid", cfg.server));
                for agent in &me.agents {
                    let what = format!("cloud {}", agent.name);
                    if !agent.allowed {
                        line(Mark::Note, &what, "not allowed for your key");
                    } else if !agent.ready {
                        line(Mark::Note, &what, "no account ready; ask your admin");
                    } else {
                        line(Mark::Ok, &what, "ready");
                        // Only a name that is one word of a command line.
                        if sub_wire::proto::valid_agent_name(&agent.name).is_ok() {
                            let command = if agent.acp == Some(false) {
                                "pty"
                            } else {
                                "--agent"
                            };
                            start.get_or_insert(format!("{} {command} {}", prog(), agent.name));
                        }
                    }
                }
            }
            Err(error) => {
                broken = true;
                line(Mark::Bad, "server", &format!("{}: {error}", cfg.server));
            }
        }
    }

    for agent in local(&cfg) {
        if agent.available {
            line(Mark::Ok, &agent.id, &agent.command.join(" "));
            start.get_or_insert(format!("{} --agent {}", prog(), agent.id));
        } else {
            line(Mark::Note, &agent.id, &agent.reason);
        }
    }

    // Cloud agents run their shell commands here with it.
    match sub_host::look::look_path("bash") {
        Some(bash) => line(Mark::Ok, "bash", &bash.display().to_string()),
        None => line(
            Mark::Note,
            "bash",
            "not on PATH; cloud agents cannot run commands here",
        ),
    }

    let paths = Paths::for_config(&path)?;
    let ping = tokio::task::spawn_blocking(move || ipc::ping(&paths, Duration::from_secs(2)));
    match ping.await? {
        Ok(host) if host.version == sub_host::VERSION => {
            let text = format!("running, {} live session(s)", host.live);
            line(Mark::Ok, "local host", &text);
        }
        Ok(host) => {
            let text = format!(
                "version {} runs, {} live session(s); {} replaces it once nobody uses it",
                host.version,
                host.live,
                sub_host::VERSION
            );
            line(Mark::Note, "local host", &text);
        }
        Err(IpcError::NotRunning) => line(Mark::Ok, "local host", "starts when needed"),
        Err(error) => {
            broken = true;
            line(Mark::Bad, "local host", &error.to_string());
        }
    }

    if let Some(news) = crate::update::news() {
        line(Mark::Note, "update", &news);
    }

    let end = match &start {
        Some(command) => format!("\nStart with: {command}"),
        None => format!(
            "\nNo agent can start yet. Connect to a server or install a local agent.\nTo look around first: {} demo",
            prog()
        ),
    };
    let _ = writeln!(std::io::stdout(), "{end}");
    Ok(i32::from(broken || start.is_none()))
}
