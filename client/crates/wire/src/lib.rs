//! Configuration, the WebSocket frame protocol, transcript encryption and
//! the sync policy, byte-compatible with the Go packages the server uses.
//!
//! `tests/compare` runs the Go code next to this crate on the same input.
//! Where the two differ on purpose, the item's doc comment says so.

pub mod acp;
pub mod config;
pub mod crypto;
pub mod json;
pub mod login;
pub mod privacy;
pub mod program;
pub mod proto;
pub mod syncpolicy;

mod fold;
mod secret;

pub use secret::{Base64, Base64Error, Secret};
