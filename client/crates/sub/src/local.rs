//! `sub-next acp local:<agent>` and `sub-next host`: the Local Host's
//! command line, the same as the Go client's.

use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::Duration;

use anyhow::{Context, bail};
use sub_host::host::{Host, Options};
use sub_host::ipc::{self, IpcError};
use sub_host::paths::Paths;
use sub_host::serve::{Stop, serve};
use sub_host::{Index, VERSION};

/// How long an auto-started Host waits with no client and no live session
/// before it exits (spec §13.4).
const IDLE_EXIT: Duration = Duration::from_secs(60);

/// The config path given, or the default one.
pub fn config_path(given: Option<PathBuf>) -> anyhow::Result<PathBuf> {
    match given {
        Some(path) => Ok(path),
        None => Ok(sub_wire::config::default_client_path()?),
    }
}

/// Relays ACP between stdio and the Local Host, starting one when none
/// runs, with `agent` as the connection's default agent.
pub fn acp(config: &Path, agent: &str) -> anyhow::Result<()> {
    let paths = Paths::for_config(config)?;
    let start = || -> std::io::Result<()> {
        let exe = sub_wire::program::own()?;
        let abs = std::path::absolute(config)?;
        let abs = abs.to_string_lossy();
        ipc::start_detached(&paths, &exe, &["host", "--auto", "--config", &abs])
    };
    let conn = ipc::connect_configured(&paths, VERSION, agent, Some(&start), config)?;
    ipc::pipe(conn, std::io::stdin(), std::io::stdout())?;
    Ok(())
}

/// `sub host [status|stop]`, or serve when `op` is empty.
pub fn host(config: &Path, op: &str, auto: bool, stop: &Stop) -> anyhow::Result<()> {
    let paths = Paths::for_config(config)?;
    match op {
        "status" => {
            let reply = ipc::ping(&paths, Duration::from_secs(2))?;
            println!(
                "Local Host {}: running, {} live session(s), socket {}",
                reply.version,
                reply.live,
                paths.socket.display()
            );
            return Ok(());
        }
        "stop" => {
            ipc::stop(&paths)?;
            println!("Local Host stopped");
            return Ok(());
        }
        "" => {}
        other => bail!("unknown command {other:?} (want status or stop)"),
    }
    if auto {
        ipc::detach_self();
    }
    sub_wire::config::load_client(config)?;
    let listener = match ipc::listen(&paths) {
        Ok(listener) => Arc::new(listener),
        Err(IpcError::Running) => match ipc::ping(&paths, Duration::from_secs(2)) {
            // Say whose Host it is: the Go and Rust Hosts never share a config.
            Ok(reply) => bail!(
                "a Local Host {} is already running for this config (socket {})",
                reply.version,
                paths.socket.display()
            ),
            Err(_) => bail!(IpcError::Running),
        },
        Err(e) => return Err(e.into()),
    };
    let index = Index::open(&paths.index()).context("session index")?;
    let config = std::path::absolute(config)?;
    let cloud = sub_host::cloud::Cloud::new(&sub_wire::program::own()?, &config)
        .map_err(anyhow::Error::msg)?;
    let load = Arc::new(move || sub_wire::config::load_client(&config).map_err(|e| e.to_string()));
    let mut options = Options::new(VERSION, load, index);
    options.sources.push(Arc::new(cloud));
    options.native = std::env::home_dir().map(sub_host::NativeHomes::from_env);
    options.handoff = sub_host::handoff::default_dir();
    options.log = Arc::new(|line| eprintln!("{} {line}", now()));
    let host = Host::new(options);
    host.log(&format!(
        "Local Host {VERSION} listening on {} (pid {})",
        paths.socket.display(),
        std::process::id()
    ));
    serve(&host, &listener, stop, auto.then_some(IDLE_EXIT))?;
    Ok(())
}

fn now() -> String {
    chrono::Local::now().to_rfc3339_opts(chrono::SecondsFormat::Secs, true)
}

/// Waits for Ctrl-C, or on Unix also SIGTERM.
pub async fn interrupted() {
    #[cfg(unix)]
    {
        use tokio::signal::unix::{SignalKind, signal};
        match signal(SignalKind::terminate()) {
            Ok(mut term) => tokio::select! {
                _ = tokio::signal::ctrl_c() => {}
                _ = term.recv() => {}
            },
            Err(_) => {
                let _ = tokio::signal::ctrl_c().await;
            }
        }
    }
    #[cfg(not(unix))]
    {
        let _ = tokio::signal::ctrl_c().await;
    }
}
