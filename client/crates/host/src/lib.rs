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
pub mod private;
pub mod runtime;
pub mod serve;
pub mod source;
pub mod workspace;

pub use host::{ConnHandle, Host, Options, Timers};
pub use index::{Index, SessionRecord};
pub use native::NativeHomes;
pub use runtime::Link;
pub use source::{Local, Source};

/// Set at build time by `SUB2AGENT_VERSION`, as the Go client's is by
/// `-X main.version`. A Host and its clients share [`ipc::PROTOCOL_VERSION`],
/// not this.
pub const VERSION: &str = match option_env!("SUB2AGENT_VERSION") {
    Some(v) => v,
    None => "dev",
};

/// The numbers of a released version; none for a development build.
pub fn release(version: &str) -> Option<[u64; 3]> {
    let mut parts = version.split('.').map(|part| {
        let digits = !part.is_empty() && part.bytes().all(|b| b.is_ascii_digit());
        digits.then(|| part.parse().ok()).flatten()
    });
    let release = [parts.next()??, parts.next()??, parts.next()??];
    parts.next().is_none().then_some(release)
}

#[cfg(test)]
mod tests {
    use super::release;

    #[test]
    fn only_released_versions_compare() {
        assert!(release("0.10.0") > release("0.9.9"));
        for v in [
            "dev",
            "0.2",
            "0.2.3.4",
            "0.0.0-dev.g768179e",
            "0.2.3-rc.1",
            "+1.2.3",
        ] {
            assert_eq!(release(v), None, "{v}");
        }
    }
}
