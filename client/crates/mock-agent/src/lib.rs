//! `sub-mock-agent`: a scriptable ACP v1 agent over stdio, for testing sub
//! and for `sub demo`.
//!
//! Usage: `sub-mock-agent [--scenario <path>]` (or `$SUB_MOCK_SCENARIO`), or
//! `sub-mock-agent convert <transcript>` to make a scenario from a real session.
//! stdout carries ACP only; logs go to stderr. Set `SUB_MOCK_TRACE=1` to
//! log every JSON-RPC line.

use std::path::PathBuf;
use std::process::ExitCode;
use std::sync::Arc;

/// Logs to stderr; stdout is reserved for the protocol.
macro_rules! log {
    ($($arg:tt)*) => {
        eprintln!("[sub-mock-agent] {}", format_args!($($arg)*))
    };
}

mod agent;
mod convert;
mod demo;
mod login;
mod prompt;
mod scenario;
mod server;
mod sessions;
mod step;
mod store;
mod turn;

use crate::scenario::Scenario;
use crate::store::StateDir;

const SCENARIO_ENV: &str = "SUB_MOCK_SCENARIO";
const SPEED_ENV: &str = "SUB_MOCK_SPEED";
const TRACE_ENV: &str = "SUB_MOCK_TRACE";
const USAGE: &str = "\
Usage: sub-mock-agent [--scenario <path>] [--speed <n>]
       sub-mock-agent convert <transcript.jsonl> [--out <path>] [--force]

A scriptable ACP v1 agent speaking JSON-RPC on stdin/stdout.

Options:
  --scenario <path>  Scenario JSON (default: $SUB_MOCK_SCENARIO, else the built-in demo)
  --speed <n>        Play n times faster than written; 0 leaves out every pause
                     (default: $SUB_MOCK_SPEED, else the scenario's `speed`, else 1)
  -h, --help         Show this help

Commands:
  convert            Turn a local Claude Code or Codex transcript into a private
                     scenario (see `sub-mock-agent convert --help`)

Environment:
  SUB_MOCK_SCENARIO  Scenario JSON path
  SUB_MOCK_SPEED     Playback speed, like --speed
  SUB_MOCK_STATE     State directory (auth marker, sessions/); default: in memory,
                      which terminal login refuses
  SUB_MOCK_TRACE     Log every JSON-RPC line to stderr when set

Arguments listed by a terminal auth method in the scenario run the
interactive login instead of the agent.
";

/// The `sub-mock-agent` program.
pub fn main() -> ExitCode {
    match run() {
        Ok(code) => code,
        Err(err) => {
            log!("error: {err:#}");
            ExitCode::from(2)
        }
    }
}

fn run() -> anyhow::Result<ExitCode> {
    let mut scenario_path = std::env::var_os(SCENARIO_ENV)
        .filter(|value| !value.is_empty())
        .map(PathBuf::from);
    let mut speed = std::env::var(SPEED_ENV)
        .ok()
        .filter(|value| !value.is_empty());
    let mut rest = Vec::new();
    let mut args = std::env::args().skip(1).peekable();
    if args.next_if(|arg| arg == "convert").is_some() {
        return convert::run(args);
    }
    while let Some(arg) = args.next() {
        if arg == "-h" || arg == "--help" {
            print!("{USAGE}");
            return Ok(ExitCode::SUCCESS);
        } else if arg == "--scenario" {
            let path = args
                .next()
                .ok_or_else(|| anyhow::anyhow!("--scenario needs a path"))?;
            scenario_path = Some(PathBuf::from(path));
        } else if let Some(path) = arg.strip_prefix("--scenario=") {
            scenario_path = Some(PathBuf::from(path));
        } else if arg == "--speed" {
            let value = args
                .next()
                .ok_or_else(|| anyhow::anyhow!("--speed needs a number"))?;
            speed = Some(value);
        } else if let Some(value) = arg.strip_prefix("--speed=") {
            speed = Some(value.to_string());
        } else {
            rest.push(arg);
        }
    }

    let mut scenario = match &scenario_path {
        Some(path) => Scenario::load(path)?,
        None => Scenario::default(),
    };
    if let Some(speed) = speed {
        let speed = speed
            .parse()
            .map_err(|_| anyhow::anyhow!("speed must be a number, got `{speed}`"))?;
        scenario.speed = scenario::check_speed(speed)?;
    }
    let state = StateDir::resolve(&scenario);
    if let Some(method) = login::requested_method(&scenario, &rest) {
        return Ok(login::run(&state, method));
    }
    if let Some(arg) = rest.first() {
        anyhow::bail!("unexpected argument `{arg}` (see --help)");
    }

    let runtime = tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()?;
    runtime.block_on(serve(scenario, state))?;
    Ok(ExitCode::SUCCESS)
}

/// Serves a scenario, given as JSON, on stdio until the client leaves.
/// Nothing is kept.
pub async fn serve_scenario(scenario: &str) -> anyhow::Result<()> {
    let agent = agent::MockAgent::new(Scenario::parse(scenario)?, StateDir::default());
    server::serve(Arc::new(agent), agent_client_protocol::Stdio::new()).await?;
    Ok(())
}

async fn serve(scenario: Scenario, state: StateDir) -> anyhow::Result<()> {
    match &state.root() {
        Some(root) => log!("state directory: {}", root.display()),
        None => log!("no state directory; sessions and auth live in memory"),
    }
    let agent = Arc::new(agent::MockAgent::new(scenario, state));
    let mut transport = agent_client_protocol::Stdio::new();
    if std::env::var_os(TRACE_ENV).is_some() {
        transport = transport.with_debug(|line, direction| log!("{direction:?} {line}"));
    }
    server::serve(agent, transport).await?;
    Ok(())
}
