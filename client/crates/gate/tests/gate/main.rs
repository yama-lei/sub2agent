//! Tests of the gate and its tools on real files and processes.
#![allow(clippy::unwrap_used)]

#[cfg(unix)]
mod compare;
#[cfg(unix)]
mod files;
mod native;
mod ported;
#[cfg(unix)]
mod processes;
#[cfg(unix)]
mod secrets;
mod support;
