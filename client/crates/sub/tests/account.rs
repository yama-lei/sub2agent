//! `sub account`: what the Herdr page reads, against a real loopback server.
#![cfg(unix)]
#![allow(clippy::expect_used, reason = "failures should panic")]

use std::io::{BufRead as _, BufReader, Write as _};
use std::net::TcpListener;
use std::path::Path;
use std::process::{Command, Output, Stdio};

use serde_json::{Value, json};

const KEY: &str = "sub_k_private";

/// Answers each request by its method and path; anything else is a 404.
fn serve(answers: Vec<(&'static str, u16, Value)>) -> String {
    let listener = TcpListener::bind("127.0.0.1:0").expect("listen");
    let address = listener.local_addr().expect("address");
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            let mut stream = stream.expect("stream");
            let mut lines = BufReader::new(stream.try_clone().expect("clone")).lines();
            let request = lines.next().expect("request").expect("line");
            let mut allowed = false;
            for line in lines.by_ref() {
                let line = line.expect("header");
                allowed |= line.eq_ignore_ascii_case(&format!("authorization: bearer {KEY}"));
                if line.is_empty() {
                    break;
                }
            }
            let asked = request.trim_end_matches(" HTTP/1.1");
            let found = answers.iter().find(|(wanted, ..)| *wanted == asked);
            let (status, body) = match found {
                _ if !allowed => (401, json!("no key")),
                Some((_, status, body)) => (*status, body.clone()),
                None => (404, json!("not here")),
            };
            let body = body.to_string();
            write!(
                stream,
                "HTTP/1.1 {status} x\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            )
            .expect("answer");
        }
    });
    format!("http://{address}")
}

fn account(dir: &Path, config: &str, args: &[&str]) -> Output {
    let path = dir.join("config.toml");
    std::fs::write(&path, config).expect("config");
    Command::new(env!("CARGO_BIN_EXE_sub-next"))
        .args(["account", "--config"])
        .arg(&path)
        .args(args)
        .current_dir(dir)
        .env_clear()
        .env("HOME", dir)
        .env("SUB2AGENT_PROG", "sub")
        .stdin(Stdio::null())
        .output()
        .expect("run sub")
}

/// The answer, which never holds the key.
fn answer(out: &Output) -> Value {
    let text = String::from_utf8_lossy(&out.stdout);
    let errors = String::from_utf8_lossy(&out.stderr);
    assert!(out.status.success(), "{text}{errors}");
    assert!(
        !text.contains(KEY) && !errors.contains(KEY),
        "{text}{errors}"
    );
    serde_json::from_str(&text).expect("JSON")
}

fn signed_in(server: &str) -> String {
    format!("server = {server:?}\ntoken = {KEY:?}\n")
}

#[test]
fn account_prints_the_account_its_usage_and_quota_without_the_key() {
    let dir = tempfile::tempdir().expect("dir");
    let window = json!({"name": "5h", "used_percent": 40.0, "resets_at": 9});
    let server = serve(vec![
        (
            "GET /v1/me",
            200,
            json!({"user": "ann", "admin": true, "daily_budget_usd": 5.0,
            "spent_today_usd": 1.5, "day_start": 1,
            "agents": [{"name": "claude", "allowed": true, "ready": true}]}),
        ),
        (
            "GET /v1/usage?days=30",
            200,
            json!({"since": 1, "days": [], "models": []}),
        ),
        (
            "GET /v1/quota",
            200,
            json!({"accounts": [
            {"agent": "claude", "account": "#1", "windows": [window]}]}),
        ),
    ]);
    let got = answer(&account(dir.path(), &signed_in(&server), &["--days", "30"]));
    assert_eq!(got["signed_in"], true);
    assert_eq!(got["server"], server);
    assert_eq!(got["me"]["user"], "ann");
    assert_eq!(got["usage"]["since"], 1);
    assert_eq!(
        got["quota"]["accounts"][0]["windows"][0]["used_percent"],
        40.0
    );
    assert_eq!(got["errors"], json!({}));
}

#[test]
fn account_says_who_is_not_signed_in_and_why() {
    let dir = tempfile::tempdir().expect("dir");
    let got = answer(&account(dir.path(), "", &[]));
    assert_eq!(
        (&got["signed_in"], &got["errors"]),
        (&json!(false), &json!({}))
    );

    let server = serve(vec![("GET /v1/me", 403, json!(KEY))]);
    let got = answer(&account(dir.path(), &signed_in(&server), &[]));
    assert_eq!(got["signed_in"], false);
    assert!(
        got["errors"]["me"]
            .as_str()
            .is_some_and(|e| e.contains("refused")),
        "{got}"
    );
}

/// One failed read does not hide the others.
#[test]
fn account_keeps_what_an_older_server_does_offer() {
    let dir = tempfile::tempdir().expect("dir");
    let me = json!({"user": "ann", "admin": false, "daily_budget_usd": 0.0,
        "spent_today_usd": 0.0, "day_start": 1, "agents": []});
    let server = serve(vec![("GET /v1/me", 200, me)]);
    let got = answer(&account(dir.path(), &signed_in(&server), &[]));
    assert_eq!(got["me"]["user"], "ann");
    assert_eq!(got["quota"], Value::Null);
    assert!(
        got["errors"]["quota"].is_string() && got["errors"]["usage"].is_string(),
        "{got}"
    );
}

#[test]
fn account_has_the_server_read_the_quota_now() {
    let dir = tempfile::tempdir().expect("dir");
    let server = serve(vec![(
        "POST /v1/quota/refresh",
        200,
        json!({"accounts": []}),
    )]);
    let got = answer(&account(
        dir.path(),
        &signed_in(&server),
        &["--refresh-quota"],
    ));
    assert_eq!(got["quota"], json!({"accounts": []}));
}
