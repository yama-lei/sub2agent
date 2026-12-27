//! What someone sees who installed the client and set nothing up yet.
#![cfg(unix)]
#![allow(clippy::expect_used, reason = "failures should panic")]

use std::os::unix::fs::PermissionsExt;
use std::path::Path;
use std::process::{Command, Output, Stdio};

/// Runs `sub` as a new user with only `dir/bin` on PATH.
fn sub(dir: &Path, args: &[&str]) -> Output {
    let home = dir.join("home");
    std::fs::create_dir_all(&home).expect("home");
    Command::new(env!("CARGO_BIN_EXE_sub-next"))
        .args(args)
        .current_dir(&home)
        .env_clear()
        .env("PATH", dir.join("bin"))
        .env("HOME", &home)
        .env("XDG_RUNTIME_DIR", dir.join("run"))
        .env("SUB2AGENT_PROG", "sub")
        .stdin(Stdio::null())
        .output()
        .expect("run sub")
}

fn program(dir: &Path, name: &str) {
    let path = dir.join("bin").join(name);
    std::fs::create_dir_all(dir.join("bin")).expect("bin");
    std::fs::write(&path, "#!/bin/sh\nexit 0\n").expect("program");
    std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o755)).expect("mode");
}

fn text(bytes: &[u8]) -> String {
    String::from_utf8_lossy(bytes).into_owned()
}

/// `sub -p` told a user without a server to run `sub run -- <agent>` and
/// use /login, which neither connects nor names an agent.
#[test]
fn print_without_a_server_says_how_to_connect() {
    let dir = tempfile::tempdir().expect("dir");
    let out = sub(dir.path(), &["-p", "hello"]);
    let err = text(&out.stderr);
    assert_eq!(out.status.code(), Some(3), "{err}");
    assert!(err.contains("sub init --server"), "{err}");
    assert!(!err.contains("/login"), "{err}");

    program(dir.path(), "codex");
    let out = sub(dir.path(), &["-p", "hello", "--output-format", "json"]);
    let result = text(&out.stdout);
    assert_eq!(out.status.code(), Some(3), "{result}");
    assert!(result.contains("--agent local:codex"), "{result}");
}

/// `sub doctor` was taken for the name of a cloud agent.
#[test]
fn doctor_says_what_is_missing_and_how_to_get_it() {
    let dir = tempfile::tempdir().expect("dir");
    let out = sub(dir.path(), &["doctor"]);
    let shown = text(&out.stdout);
    assert_eq!(out.status.code(), Some(1), "{shown}");
    for want in ["sub init --server", "npm install -g @openai/codex", "bash"] {
        assert!(shown.contains(want), "{want} missing: {shown}");
    }

    program(dir.path(), "codex");
    program(dir.path(), "bash");
    let out = sub(dir.path(), &["doctor"]);
    let shown = text(&out.stdout);
    assert_eq!(out.status.code(), Some(0), "{shown}");
    assert!(shown.contains("sub --agent local:codex"), "{shown}");
}

#[test]
fn doctor_reports_an_unreachable_server_without_the_key() {
    let dir = tempfile::tempdir().expect("dir");
    let config = dir.path().join("config.toml");
    std::fs::write(
        &config,
        "server = \"ws://127.0.0.1:1\"\ntoken = \"sub_k_private\"\n",
    )
    .expect("config");
    program(dir.path(), "codex");
    let out = sub(
        dir.path(),
        &["doctor", "--config", config.to_str().expect("path")],
    );
    let shown = text(&out.stdout) + &text(&out.stderr);
    assert_eq!(out.status.code(), Some(1), "{shown}");
    assert!(shown.contains("127.0.0.1:1"), "{shown}");
    assert!(!shown.contains("sub_k_private"), "{shown}");
}

/// `sub update` was taken for the name of a cloud agent, too. A copy that
/// npm did not install is never replaced.
#[test]
fn update_says_how_when_npm_did_not_install_it() {
    let dir = tempfile::tempdir().expect("dir");
    let out = sub(dir.path(), &["update"]);
    let shown = text(&out.stdout);
    assert_eq!(out.status.code(), Some(1), "{shown}");
    assert!(shown.contains("npm install -g sub2agent@latest"), "{shown}");
}
