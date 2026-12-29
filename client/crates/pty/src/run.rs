//! One terminal session: the vendor's program runs on the server, and this
//! terminal shows it and types into it. Follows Go's `client.Run`.

use std::io;
use std::path::PathBuf;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};

use sub_remote::{End, Event, Options, Session, connect};
use sub_wire::config::ClientConfig;
use tokio::sync::oneshot;
use tokio::time::{Instant, sleep_until};

use crate::{Input, Screen, Terminal, find_attachment, read_clipboard};

/// Notices kept for the end; more would bury the terminal.
const MAX_NOTICES: usize = 8;

/// What to open. Empty fields take the defaults.
#[derive(Default)]
pub struct RunOptions {
    pub agent: String,
    pub model: String,
    pub cwd: Option<PathBuf>,
    pub resume_id: String,
    pub steal: bool,
    pub config_path: Option<PathBuf>,
}

/// Runs a session to its end and returns the exit code. Notices are printed
/// to stderr after the terminal is restored; an error is for the caller to
/// print, then the code is 1.
pub async fn run(config: &ClientConfig, options: RunOptions) -> Result<i32, String> {
    let mut notices = Vec::new();
    let result = session(config, options, &mut notices).await;
    // The terminal is restored here: `session` owned it.
    for notice in &notices {
        eprintln!("sub2agent: {notice}");
    }
    if let Some(panic) = crate::background_panic() {
        eprintln!("sub2agent: {panic}");
    }
    result
}

async fn session(
    config: &ClientConfig,
    run: RunOptions,
    notices: &mut Vec<String>,
) -> Result<i32, String> {
    let mut notice = |text: String| {
        if notices.len() < MAX_NOTICES {
            notices.push(text);
        }
    };
    let agent = match (run.agent, &config.default_agent) {
        (agent, _) if !agent.is_empty() => agent,
        (_, default) if !default.is_empty() => default.clone(),
        _ => "claude".into(),
    };
    let cwd = match run.cwd {
        Some(cwd) => std::path::absolute(cwd),
        None => std::env::current_dir(),
    };
    let cwd = cwd.map_err(|e| format!("cwd: {e}"))?;

    // Taken first, as Go does: the hello carries its size.
    let mut terminal = Terminal::open().map_err(|e| format!("terminal: {e}"))?;
    let size = terminal.size();
    let mut options = Options::new(agent, cwd);
    options.model = run.model;
    options.resume_id = run.resume_id;
    options.steal = run.steal;
    options.size = Some(size);
    options.config_path = run.config_path;
    let (session, mut events) = connect(config, options).await.map_err(|e| e.to_string())?;

    let mut screen = Screen::new(io::stdout(), config.terminal.predict, size);
    let mut input = Input::stdin().map_err(|e| format!("input: {e}"))?;
    let mut input_open = true;
    let reconnecting = Arc::new(AtomicBool::new(false));
    // A paste being copied to the server; keys wait behind it, as in Go.
    let mut staging: Option<oneshot::Receiver<Vec<u8>>> = None;
    let mut ended = Box::pin(ended());

    let code = loop {
        let deadline = screen.deadline().map(Instant::from_std);
        tokio::select! {
            event = events.next() => {
                let Some(event) = event else { break 1 };
                match event {
                    Event::Output(data) => {
                        terminal.observe(&data);
                        let _ = screen.remote(&data);
                    }
                    Event::Clipboard { req_id, types } => {
                        let session = session.clone();
                        tokio::spawn(async move {
                            match read_clipboard(&types).await {
                                Some(clip) => session.answer_clipboard(&req_id, clip.mime, &clip.data).await,
                                None => session.answer_clipboard(&req_id, "", &[]).await,
                            }
                        });
                    }
                    // Only ACP sessions.
                    Event::Stopped { .. } => {}
                    Event::Lost => {
                        reconnecting.store(true, Ordering::SeqCst);
                        let _ = screen.status("connection lost, reconnecting (Ctrl+C gives up)");
                    }
                    Event::Reconnected { gap } => {
                        reconnecting.store(false, Ordering::SeqCst);
                        let _ = screen.status("reconnected");
                        if gap {
                            notice("some output was lost while disconnected; the screen was redrawn".into());
                        }
                    }
                    Event::Notice(text) => notice(text),
                    // Go ignores them too: the session goes on.
                    Event::Acp(_) | Event::ServerError { .. } => {}
                    Event::Ended(End::Exited { code, .. }) => break i32::try_from(code).unwrap_or(1),
                    Event::Ended(End::Closed) => break 0,
                    Event::Ended(End::Lost(why)) => {
                        notice(why);
                        break 1;
                    }
                }
            }
            chunk = input.next(), if input_open && staging.is_none() => {
                let Some(chunk) = chunk else {
                    input_open = false;
                    continue;
                };
                if reconnecting.load(Ordering::SeqCst) {
                    // Keys are lost while away, but these give up.
                    if chunk.contains(&0x03) || chunk.contains(&0x04) {
                        session.give_up();
                    }
                    continue;
                }
                match find_attachment(&chunk) {
                    Some(_) => staging = Some(stage(&session, chunk)),
                    None => typed(&mut screen, &session, &chunk).await,
                }
            }
            staged = async { staging.as_mut()?.await.ok() }, if staging.is_some() => {
                staging = None;
                if let Some(chunk) = staged {
                    typed(&mut screen, &session, &chunk).await;
                }
            }
            size = terminal.resized() => {
                screen.resize(size);
                session.resize(size.0, size.1).await;
            }
            () = async { sleep_until(deadline.unwrap_or_else(Instant::now)).await }, if deadline.is_some() => {
                let _ = screen.tick();
            }
            code = &mut ended => {
                // The remote session waits for its idle timeout, as after a
                // lost connection.
                drop(terminal);
                crate::restore_and_exit(code)
            }
        }
    };
    // Before the notices: the next key is not ours.
    drop(input);
    drop(terminal);
    Ok(code)
}

async fn typed(screen: &mut Screen<io::Stdout>, session: &Session, chunk: &[u8]) {
    let _ = screen.typed(chunk);
    // Refused only while disconnected, and then the keys are lost anyway.
    let _ = session.send_input(chunk).await;
}

/// Copies a pasted file to the server and hands back the keys with its path
/// there, or the keys as they were.
fn stage(session: &Session, chunk: Vec<u8>) -> oneshot::Receiver<Vec<u8>> {
    let (done, staged) = oneshot::channel();
    let session = session.clone();
    tokio::spawn(async move {
        let chunk = match find_attachment(&chunk) {
            Some(file) => {
                let name = file.path.file_name().unwrap_or_default().to_string_lossy();
                match tokio::fs::read(&file.path).await {
                    Ok(bytes) => match session.stage_file(&name, &bytes).await {
                        Ok(remote) if !remote.is_empty() => file.replace(&chunk, &remote),
                        _ => chunk,
                    },
                    Err(_) => chunk,
                }
            }
            None => chunk,
        };
        let _ = done.send(chunk);
    });
    staged
}

/// A signal that ends this program; returns the exit code it calls for.
#[cfg(unix)]
async fn ended() -> i32 {
    use tokio::signal::unix::{SignalKind, signal};
    let (Ok(mut term), Ok(mut hangup)) = (
        signal(SignalKind::terminate()),
        signal(SignalKind::hangup()),
    ) else {
        return std::future::pending().await;
    };
    tokio::select! {
        _ = term.recv() => 143,
        _ = hangup.recv() => 129,
    }
}

#[cfg(windows)]
async fn ended() -> i32 {
    match tokio::signal::windows::ctrl_close() {
        Ok(mut close) => {
            close.recv().await;
            1
        }
        Err(_) => std::future::pending().await,
    }
}
