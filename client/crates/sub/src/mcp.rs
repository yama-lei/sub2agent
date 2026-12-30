//! `sub mcp serve`: this folder for the agents the user connected over MCP.

use std::path::PathBuf;

use clap::{Args, Subcommand};
use sub_remote::machine::{self, Level, Said};
use sub_wire::config::{self, ShellPolicy};

use crate::cloud::{config_path, fail};

#[derive(Subcommand)]
pub enum Mcp {
    /// Serve this folder until Ctrl-C: reading only, unless you allow more
    Serve(ServeArgs),
}

#[derive(Args)]
pub struct ServeArgs {
    /// Also let agents write files in the folder
    #[arg(long)]
    allow_write: bool,
    /// Also let agents run commands: as much as you can do yourself
    #[arg(long)]
    allow_shell: bool,
    /// What the portal calls this machine (default: its host name)
    #[arg(long)]
    name: Option<String>,
    /// Folder to serve (default: current dir)
    #[arg(long)]
    cwd: Option<PathBuf>,
    /// Path to config.toml
    #[arg(long)]
    config: Option<PathBuf>,
}

const COMMAND: &str = "mcp serve";

pub async fn serve(args: ServeArgs) -> ! {
    let path = config_path(args.config);
    let config = config::load_client(&path).unwrap_or_else(|e| fail(COMMAND, e));
    let folder = match args.cwd {
        Some(dir) => dir,
        None => std::env::current_dir().unwrap_or_else(|e| fail(COMMAND, e)),
    };
    // The real path: the portal's rights are for this folder by its name.
    let folder = folder
        .canonicalize()
        .unwrap_or_else(|e| fail(COMMAND, format!("{}: {e}", folder.display())));
    if !folder.is_dir() {
        fail(COMMAND, format!("{} is not a folder", folder.display()));
    }
    let home = std::env::home_dir();
    let real_home = home.as_ref().and_then(|h| h.canonicalize().ok());
    if folder.parent().is_none() || real_home.is_some_and(|h| h.starts_with(&folder)) {
        eprintln!(
            "WARNING: {} holds your home folder. Serve a project folder instead.",
            folder.display()
        );
    }
    if args.allow_shell && config.policy.shell == ShellPolicy::Deny {
        eprintln!("WARNING: [policy] shell = \"deny\" wins over --allow-shell: no commands.");
    }
    let options = machine::Options {
        folder,
        level: match (args.allow_shell, args.allow_write) {
            (true, _) => Level::Shell,
            (_, true) => Level::Write,
            _ => Level::Read,
        },
        name: args.name.unwrap_or_else(host_name),
        machine_id: config::machine_id(&path).unwrap_or_else(|e| fail(COMMAND, e)),
        version: sub_host::VERSION.into(),
        home,
        config_path: Some(path),
        network: sub_remote::Network::from_env(),
    };
    let served = machine::serve(&config, options, show, crate::local::interrupted()).await;
    match served {
        Ok(()) => std::process::exit(0),
        Err(sub_remote::Error::Rejected { message, .. }) => fail(COMMAND, message),
        Err(e) => fail(COMMAND, e),
    }
}

fn show(said: Said) {
    let now = chrono::Local::now().format("%H:%M:%S");
    match said {
        Said::Online { folder, level } => {
            let may = match level {
                Level::Read => "read files",
                Level::Write => "read and write files",
                Level::Shell => "read and write files and run any command as you",
            };
            eprintln!("{now}  Serving {folder}. Agents you allow in the portal may {may}.");
        }
        Said::Lost(why) => eprintln!("{now}  Connection lost ({why}). Trying again."),
        Said::Call {
            from,
            tool,
            detail,
            refused,
        } => match refused {
            None => eprintln!("{now}  {from}  {tool}  {detail}"),
            Some(why) => eprintln!("{now}  {from}  {tool}  {detail}  REFUSED: {why}"),
        },
    }
}

fn host_name() -> String {
    #[cfg(unix)]
    let name = rustix::system::uname()
        .nodename()
        .to_string_lossy()
        .into_owned();
    #[cfg(not(unix))]
    let name = std::env::var("COMPUTERNAME").unwrap_or_default();
    name
}
