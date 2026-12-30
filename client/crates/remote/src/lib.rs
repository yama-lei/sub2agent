//! The connection to `sub2agentd`. No terminal code belongs in this crate.
//!
//! [`connect`] opens a session and returns two halves:
//! - [`Session`], a cloneable handle that sends: keys, size, ACP messages,
//!   files, clipboard answers;
//! - [`Events`], what the session's owner has to handle: output, ACP
//!   messages, clipboard requests, the state of the connection, the end.
//!
//! The rest happens inside: keepalive, reconnecting to the same session, the
//! project and transcript sync, and the agent's tool calls, which all run
//! through the local gate (`sub-gate`).

pub mod account;
pub mod acp;
mod address;
mod dial;
mod error;
mod hints;
mod link;
pub mod machine;
mod mcp;
mod outbox;
mod proxy;
pub mod push;
mod session;
mod tools;
mod transcripts;

pub use address::session_url;
pub use dial::Network;
pub use error::Error;
pub use hints::check_configured;
pub use session::{End, Event, Events, NotSent, Options, Session, connect};
