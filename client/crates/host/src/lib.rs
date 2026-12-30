//! The Local Host of the sub2agent client (spec §13): one process per user
//! and config that runs local agents for every client, keeps the session
//! index and lets several terminals share a session.
//!
//! [`Host`] is the state machine; [`serve`] puts it on a local socket and
//! [`ipc`] reaches it from a client. [`client`] is the API for in-process
//! users such as the TUI.

pub mod agents;
pub mod bridge;
pub mod client;
pub mod cloud;
pub mod codex;
mod display;
pub mod handoff;
pub mod host;
pub mod index;
pub mod ipc;
pub mod jsonrpc;
pub mod look;
mod native;
pub mod opencode;
pub mod outbox;
pub mod paths;
mod private;
pub mod runtime;
pub mod serve;
pub mod source;
pub mod workspace;

pub use host::{ConnHandle, Host, Options, Timers};
pub use index::{Index, SessionRecord};
pub use native::NativeHomes;
pub use runtime::Link;
pub use source::{Local, Source};

/// The version a Host and its clients must share: set at build time by
/// `SUB2AGENT_VERSION`, as the Go client's is by `-X main.version`.
pub const VERSION: &str = match option_env!("SUB2AGENT_VERSION") {
    Some(v) => v,
    None => "dev",
};
