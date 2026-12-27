//! The full-screen terminal interface. No network or security decisions here.

mod account;
mod app;
mod attach;
mod blocks;
mod browser;
mod cards;
mod changes;
mod choices;
mod clipboard;
mod commands;
mod composer;
mod dialog;
mod editor;
mod export;
mod files;
mod form;
mod handoff;
mod history;
mod look;
mod menu;
mod modes;
mod notify;
mod outside;
mod page;
mod picker;

mod questions;
mod reader;
mod search;
mod select;
mod server;
pub mod sessions;
mod settings;
mod shades;
mod shell;
mod signals;
mod terminal;
mod theme;
mod transcript;
mod view;
mod vim;

use std::future::poll_fn;
use std::io::{IsTerminal, Write};
use std::path::PathBuf;
use std::task::Poll;
use std::time::{Duration, Instant};

use acp_client::{AgentCommand, AgentEvent};
use anyhow::Context;
use crossterm::event::EventStream;
use futures::StreamExt;
use tokio::sync::mpsc::{UnboundedReceiver, unbounded_channel};

use app::App;
pub use app::{AgentChoice, Agents, CloudCommand};
pub use sessions::Start;
use signals::Signals;
use terminal::Screen;

/// The shortest time between two frames.
const FRAME: Duration = Duration::from_millis(8);
/// Events handled before the screen gets a chance to be drawn.
const BATCH: usize = 256;

/// How the program was started.
pub struct Options {
    pub agent: AgentCommand,
    pub cwd: PathBuf,
    pub start: Start,
    /// What `/agent` offers; empty hides it. Without an agent command the
    /// interface starts with this list.
    pub agents: Agents,
}

/// A conversation that can be reopened later.
pub struct Ended {
    pub session_id: String,
    pub managed: bool,
    pub background: bool,
    pub title: Option<String>,
    /// The agent at the end, which `/agent` may have changed.
    pub agent: AgentCommand,
}

/// Runs the interface until the user quits.
pub async fn run(options: Options) -> anyhow::Result<Option<Ended>> {
    if !std::io::stdin().is_terminal() || !std::io::stdout().is_terminal() {
        anyhow::bail!("this command needs an interactive terminal");
    }
    let mut signals = Signals::new().context("signals cannot be handled")?;
    let (tasks, mut results) = unbounded_channel();
    let mut app = App::new(
        options.agent,
        options.cwd,
        options.start,
        tasks,
        Instant::now(),
    );
    app.agents = options.agents;
    let mut screen = Screen::open().context("the terminal cannot be used")?;
    let ended = event_loop(&mut app, &mut screen, &mut signals, &mut results).await;

    // The user gets the terminal back before the agent has stopped.
    drop(screen);
    app.abort();
    let farewell = app.farewell();
    if let Some(connection) = app.connection.take() {
        tokio::select! {
            () = connection.shutdown() => {}
            // In a hurry: dropping the connection kills the agent.
            () = signals.recv() => {}
        }
    }
    if let Some(message) = terminal::background_panic() {
        // The terminal may be gone; `eprintln!` would panic then.
        let _ = writeln!(std::io::stderr(), "sub: internal error: {message}");
    }
    ended.map(|()| farewell)
}

async fn event_loop(
    app: &mut App,
    screen: &mut Screen,
    signals: &mut Signals,
    results: &mut UnboundedReceiver<app::Task>,
) -> anyhow::Result<()> {
    let mut input = EventStream::new();
    let mut agent: Option<UnboundedReceiver<AgentEvent>> = None;
    let mut dirty = false;
    let mut last = Instant::now();
    let mut bell = notify::Bell::default();
    let mut herdr = std::env::var_os("HC_TERMINAL_ID")
        .filter(|id| !id.is_empty())
        .map(|_| notify::Herdr::default());
    // The history belongs to the profile. Loading it again at each agent
    // switch would prepend another copy to the same composer.
    app.load_history();
    let picking = app.command.command.is_empty();
    if picking {
        app.welcome_until = Some(last + Duration::from_millis(960));
    }
    screen.draw(|frame| view::draw(app, frame, last))?;
    if picking {
        app.pick_first_agent(last);
    }
    if !picking {
        app.connect();
    }

    while !app.quit {
        if let Some(reporter) = &mut herdr {
            reporter.update(app)?;
        }
        if app.welcome_until.is_some_and(|at| Instant::now() >= at) {
            app.welcome_until = None;
            dirty = true;
        }
        if let Some(text) = app.copy.take() {
            clipboard::copy(&text);
        }
        if let Some(outside) = app.outside.take() {
            // Its own reader would take keys from the other program.
            drop(input);
            screen.leave();
            let back = outside::run(outside, signals).await;
            screen.come_back()?;
            input = EventStream::new();
            app.came_back(back, Instant::now());
            dirty = true;
        }
        let now = Instant::now();
        if dirty && now >= last + FRAME {
            app.expire(now);
            if app.welcome_until.is_some_and(|at| now >= at) {
                app.welcome_until = None;
            }
            if app.quit {
                break;
            }
            if std::mem::take(&mut app.redraw) {
                screen.clear()?;
            }
            screen.draw(|frame| view::draw(app, frame, now))?;
            let mut out = std::io::stdout();
            bell.title(&mut out, &app.title())?;
            if let Some(news) = app.news()
                && app.notify.unwrap_or(app.away)
            {
                bell.ring(&mut out, &news)?;
            }
            last = now;
            dirty = false;
        }
        let wake = if dirty {
            Some(last + FRAME)
        } else if app.welcome_until.is_some() {
            Some(now + Duration::from_millis(90))
        } else {
            app.wake_at(now)
        };
        tokio::select! {
            // Keys before output: a flood from the agent must not delay them.
            biased;
            () = signals.recv() => return Ok(()),
            event = input.next() => {
                let mut next = event;
                for index in 0..BATCH {
                    match next {
                        Some(Ok(event)) => app.input(event, Instant::now()),
                        // The terminal is gone.
                        Some(Err(_)) | None => return Ok(()),
                    }
                    // Polling again would discard the next batch's first
                    // event, or leave a reader waiting on the shell's tty.
                    if index + 1 == BATCH || app.quit || app.outside.is_some() {
                        break;
                    }
                    // Polled with this task's own waker: the stream keeps the
                    // first one it sees.
                    next = match poll_fn(|cx| Poll::Ready(input.poll_next_unpin(cx))).await {
                        Poll::Ready(event) => event,
                        _ => break,
                    };
                }
            }
            () = tokio::time::sleep_until(wake.unwrap_or(now).into()), if wake.is_some() => {}
            Some(task) = results.recv() => {
                if let Some(events) = app.task(task, Instant::now()) {
                    agent = Some(events);
                }
            }
            event = receive(&mut agent) => {
                match event {
                    Some(event) => app.agent(event, Instant::now()),
                    None => agent = None,
                }
                for _ in 1..BATCH {
                    let Some(Ok(event)) = agent.as_mut().map(UnboundedReceiver::try_recv) else {
                        break;
                    };
                    app.agent(event, Instant::now());
                }
            }
        }
        dirty = true;
    }
    Ok(())
}

async fn receive(agent: &mut Option<UnboundedReceiver<AgentEvent>>) -> Option<AgentEvent> {
    match agent {
        Some(events) => events.recv().await,
        None => std::future::pending().await,
    }
}
