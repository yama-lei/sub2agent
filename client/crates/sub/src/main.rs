//! The installed `sub` and `sub2agent` client.

mod account;
mod agents;
mod cloud;
mod demo;
mod doctor;
mod local;
mod managed;
mod mcp;
mod print;
mod prompt;
mod update;

use std::io::{IsTerminal, Write};
use std::path::PathBuf;

use clap::{Args, CommandFactory, Parser, Subcommand};
use sub_tui::{Ended, Options, Start};

#[derive(Parser)]
#[command(
    name="sub",version=sub_host::VERSION,
    about="Develop in this folder with a local or cloud agent",
    args_conflicts_with_subcommands=true,
    after_help="Run without arguments to choose an agent. Use sub pty <agent> for the native terminal."
)]
struct Cli {
    #[command(subcommand)]
    command: Option<Command>,
    #[command(flatten)]
    ui: managed::Ui,
}

#[derive(Subcommand)]
enum Command {
    // Also, outside clap: `sub-next [pty] <agent> [flags]`, the vendor's own
    // terminal program run on the server.
    /// Open the full-screen agent picker
    Ui(managed::Ui),
    /// List conversations for this folder
    Sessions {
        #[command(flatten)]
        project: managed::Project,
        /// Return an array of the current workspace's sessions
        #[arg(long)]
        json: bool,
    },
    /// Join an existing live session without restarting it
    Attach {
        id: String,
        #[command(flatten)]
        project: managed::Project,
    },
    /// Stop this session's active turn for all terminals and discard its queue
    Stop {
        id: String,
        #[command(flatten)]
        project: managed::Project,
    },
    /// Open a conversation by ID or title, or choose from the list
    Resume {
        id: Option<String>,
        #[command(flatten)]
        project: managed::Project,
    },
    /// Internal ACP relay with no agent filter
    #[command(hide = true)]
    HostRelay {
        #[arg(long)]
        config: PathBuf,
    },
    /// Open the terminal interface on any ACP agent: sub run -- <command>
    #[command(after_help = PRINT_HELP)]
    Run(Run),
    /// Serve ACP on stdio for an editor: a cloud agent, or local:<agent> through the Local Host
    Acp(cloud::AcpArgs),
    /// Set server and key without a prompt, for scripts: `login` is for people
    Init(cloud::InitArgs),
    /// Sign in with the login string from the portal
    Login(cloud::LoginArgs),
    /// Print the account, its usage and quota as JSON, for other programs
    Account(account::AccountArgs),
    /// Upload this project's local sessions
    Sync(cloud::SyncArgs),
    /// Share this folder with the external agents you connect to the server over MCP
    #[command(subcommand)]
    Mcp(mcp::Mcp),
    /// Check the setup and say how to fix what is missing
    Doctor {
        /// Path to config.toml
        #[arg(long)]
        config: Option<PathBuf>,
    },
    /// Try the interface with a scripted agent: no login, no model, no files touched
    Demo,
    /// The agent of `demo`, on stdio
    #[command(hide = true)]
    DemoAgent,
    /// Install the newest version, or say how
    Update {
        /// What the interface starts in the background
        #[arg(long, hide = true)]
        background: bool,
    },
    /// Run the Local Host here, or `status` / `stop` it
    Host {
        op: Option<String>,
        /// Path to config.toml
        #[arg(long)]
        config: Option<PathBuf>,
        /// Exit after 60s with no client and no session
        #[arg(long)]
        auto: bool,
        /// Serve in this process (the default)
        #[arg(long)]
        foreground: bool,
    },
}

#[derive(Args)]
struct Run {
    #[command(flatten)]
    turn: Turn,
    /// The agent and its arguments
    #[arg(last = true, required = true)]
    agent: Vec<String>,
}
#[derive(Args, Default)]
struct Turn {
    /// Go on with the newest conversation of this folder
    #[arg(short, long, conflicts_with = "resume")]
    r#continue: bool,
    /// Go on with a conversation, by id or title; without either, choose one
    #[arg(short, long, value_name = "ID")]
    #[allow(clippy::option_option, reason = "what clap wants")]
    resume: Option<Option<String>>,
    /// Send one message, print the reply and exit; piped input is added to it
    #[arg(short, long, value_name = "PROMPT")]
    #[allow(clippy::option_option, reason = "what clap wants")]
    print: Option<Option<String>>,
    /// With -p: how to print
    #[arg(long, value_enum, default_value = "text", requires = "print")]
    output_format: print::Format,
}
impl Turn {
    fn start(&self) -> Start {
        match &self.resume {
            Some(wanted) => Start::Resume(wanted.clone()),
            None if self.r#continue => Start::Continue,
            None => Start::New,
        }
    }
}

#[tokio::main]
async fn main() -> anyhow::Result<()> {
    // Before an update can move the file.
    let _ = sub_wire::program::own();
    // `sub <agent>` and `sub pty <agent>`: the vendor's own terminal program,
    // run on the server, with Go's flags. Any word that is not one of our
    // commands names an agent.
    let mut args: Vec<_> = std::env::args_os().collect();
    let first = args.get(1).and_then(|a| a.to_str()).unwrap_or("");
    // As Go prints it: the npm launcher and install checks compare this line.
    if matches!(first, "-v" | "-V" | "--version" | "version") {
        let _ = writeln!(std::io::stdout(), "{} {}", cloud::prog(), sub_host::VERSION);
        return Ok(());
    }
    let ours = Cli::command()
        .get_subcommands()
        .any(|command| command.get_name() == first);
    let flag = first.split('=').next().unwrap_or_default();
    let ui_flag = matches!(
        flag,
        "-c" | "--continue"
            | "-r"
            | "--resume"
            | "-p"
            | "--print"
            | "--output-format"
            | "--agent"
            | "-C"
            | "--cwd"
            | "--config"
            | "help"
            | "-h"
            | "--help"
    );
    let piped =
        args.len() == 1 && (!std::io::stdin().is_terminal() || !std::io::stdout().is_terminal());
    if piped || (args.len() > 1 && !ours && !ui_flag) {
        let rest = args.split_off(if first == "pty" { 2 } else { 1 });
        std::process::exit(sub_pty::cli::main(&cloud::prog(), rest).await);
    }
    args[0] = cloud::prog().into();
    let parsed = Cli::parse_from(args);
    let Some(command) = parsed.command else {
        return managed::open(parsed.ui, false).await;
    };
    let run = match command {
        Command::Ui(ui) => return managed::open(ui, false).await,
        Command::Sessions { project, json } => return managed::show(project, json).await,
        Command::Stop { id, project } => return managed::stop(project, id).await,
        Command::Attach { id, project } => {
            return managed::open(managed::Ui::resume(project, Some(id)), true).await;
        }
        Command::Resume { id, project } => {
            return managed::open(managed::Ui::resume(project, id), false).await;
        }
        Command::HostRelay { config } => {
            return tokio::task::spawn_blocking(move || local::acp(&config, "")).await?;
        }
        Command::Run(run) => run,
        Command::Acp(args) => cloud::acp(args).await,
        Command::Init(args) => cloud::init(args).await,
        Command::Login(args) => cloud::login(args).await,
        Command::Account(args) => return account::run(args).await,
        Command::Sync(args) => cloud::sync(args).await,
        Command::Mcp(mcp::Mcp::Serve(args)) => mcp::serve(args).await,
        Command::Doctor { config } => std::process::exit(doctor::run(config).await?),
        Command::Demo => {
            return open(demo::agent()?, Start::New, std::env::current_dir()?, None).await;
        }
        Command::DemoAgent => return demo::serve().await,
        Command::Update { background: true } => {
            return tokio::task::spawn_blocking(update::background).await?;
        }
        Command::Update { .. } => std::process::exit(update::run()?),
        Command::Host {
            op, config, auto, ..
        } => return run_host(config, op.unwrap_or_default(), auto).await,
    };
    let mut words = run.agent.iter().cloned();
    let agent = acp_client::AgentCommand {
        command: words.next().unwrap_or_default(),
        args: words.collect(),
        env: Vec::new(),
        env_remove: Vec::new(),
        cwd: None,
    };
    let start = run.turn.start();
    if let Some(prompt) = run.turn.print {
        let code = print::run(print::Print {
            managed: false,
            agent,
            cwd: std::env::current_dir()?,
            prompt,
            format: run.turn.output_format,
            resume: run.turn.resume.or(run.turn.r#continue.then_some(None)),
        })
        .await;
        std::process::exit(code);
    }
    open(agent, start, std::env::current_dir()?, None).await
}

async fn open(
    agent: acp_client::AgentCommand,
    start: Start,
    cwd: PathBuf,
    profile: Option<PathBuf>,
) -> anyhow::Result<()> {
    let options = Options {
        agent,
        cwd: cwd.clone(),
        start,
        agents: agents::choices(&local::config_path(None)?).with_relay(managed::relay("")?),
    };
    update::start();
    if let Some(ended) = sub_tui::run(options).await? {
        farewell(&ended, &cwd, profile.as_deref());
    }
    if let Some(news) = update::news() {
        let _ = writeln!(std::io::stdout(), "{news}");
    }
    Ok(())
}

const PRINT_HELP: &str = "\
With -p, nothing asks: a permission request is refused and said so on stderr.
Exit codes with -p:
  0    the agent finished
  1    the agent failed, stopped early or went away
  2    the command line or the input is wrong
  3    the agent needs a login: run without -p and use /login
  4    a permission request was refused
  130  interrupted";

/// Says how to come back, on the normal screen.
fn farewell(ended: &Ended, cwd: &std::path::Path, profile: Option<&std::path::Path>) {
    if demo::agent().is_ok_and(|demo| demo == ended.agent) {
        let _ = writeln!(
            std::io::stdout(),
            "That was the demo. For a real agent, see: {} doctor",
            quoted(&cloud::prog())
        );
        return;
    }
    let prog = quoted(&cloud::prog());
    let resume = quoted(&format!("--resume={}", ended.session_id));
    // A raw command can include credentials, scripts and private arguments.
    let command = if ended.managed {
        let mut line = format!("{prog} {resume}");
        if std::env::current_dir().as_deref().ok() != Some(cwd) {
            line.push_str(&format!(" -C {}", quoted(&cwd.to_string_lossy())));
        }
        if let Some(path) = profile {
            line.push_str(&format!(" --config {}", quoted(&path.to_string_lossy())));
        }
        line
    } else {
        format!("{prog} run {resume} -- <original agent command>")
    };
    if ended.background {
        let _ = writeln!(
            std::io::stdout(),
            "Task continues in the background. Keep this machine online."
        );
    }
    let title = ended.title.as_deref().unwrap_or("This conversation");
    // The terminal may be gone; `println!` would panic then.
    let _ = writeln!(std::io::stdout(), "{title}\nResume it with:\n  {}", command);
}

/// A word as a POSIX shell needs it. Ids come from the agent, so control
/// characters go and nothing in them can run.
fn quoted(word: &str) -> String {
    let word: String = word.chars().filter(|c| !c.is_control()).collect();
    let plain = |c: char| c.is_ascii_alphanumeric() || "-_./:=@%+,".contains(c);
    if !word.is_empty() && word.chars().all(plain) {
        word
    } else {
        format!("'{}'", word.replace('\'', r"'\''"))
    }
}

async fn run_host(config: Option<PathBuf>, op: String, auto: bool) -> anyhow::Result<()> {
    let config = local::config_path(config)?;
    let stop = sub_host::serve::Stop::new();
    let signals = {
        let stop = stop.clone();
        tokio::spawn(async move {
            local::interrupted().await;
            stop.stop();
        })
    };
    let result = tokio::task::spawn_blocking(move || local::host(&config, &op, auto, &stop)).await;
    signals.abort();
    result?
}
