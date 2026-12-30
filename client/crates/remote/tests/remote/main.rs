//! The client against the real Go `sub2agentd`, with scripts for vendor CLIs.
//! Unix only: the vendor CLIs are Python scripts started by their path.
#![cfg(unix)]
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod account;
mod acp;
mod dial;
mod mcp;
mod reattach;
mod relay;
mod server;
mod session;
mod transcripts;
