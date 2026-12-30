//! Against a real HTTP server on the loopback interface.
#![allow(clippy::unwrap_used)]

use std::io::{BufRead, BufReader, Read, Write};
use std::net::TcpListener;
use std::sync::mpsc::{Receiver, channel};

use sub_api::{Api, ApiError};
use sub_wire::Secret;
use sub_wire::config::ClientConfig;

/// Answers every request with `response`; returns the requests.
fn serve(status: &str, body: &str) -> (Api, Receiver<String>) {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let address = listener.local_addr().unwrap();
    let response = format!(
        "HTTP/1.1 {status}\r\nContent-Length: {}\r\nConnection: close\r\n\
         Location: http://{address}/elsewhere\r\n\r\n{body}",
        body.len()
    );
    let (sender, requests) = channel();
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            let mut reader = BufReader::new(stream.unwrap());
            let (mut head, mut length) = (String::new(), 0);
            while !head.ends_with("\r\n\r\n") {
                let start = head.len();
                reader.read_line(&mut head).unwrap();
                let line = head[start..].to_ascii_lowercase();
                if let Some(value) = line.strip_prefix("content-length:") {
                    length = value.trim().parse().unwrap();
                }
            }
            let mut body = vec![0; length];
            reader.read_exact(&mut body).unwrap();
            head.push_str(&String::from_utf8(body).unwrap());
            sender.send(head).unwrap();
            let _ = reader.get_mut().write_all(response.as_bytes());
        }
    });
    let config = ClientConfig {
        server: format!("ws://{address}"),
        token: Secret::new("sub_k_secret"),
        ..ClientConfig::default()
    };
    (Api::new(&config).unwrap(), requests)
}

#[tokio::test]
async fn reads_the_account_with_the_key() {
    let (api, requests) = serve("200 OK", r#"{"user":"ann","admin":true,"new_field":1}"#);
    assert_eq!(api.me().await.unwrap().user, "ann");
    let request = requests.recv().unwrap();
    assert!(request.starts_with("GET /v1/me HTTP/1.1"), "{request}");
    assert!(
        request
            .to_ascii_lowercase()
            .contains("authorization: bearer sub_k_secret"),
        "{request}"
    );
    let (api, requests) = serve("200 OK", "{}");
    api.usage(30).await.unwrap();
    assert!(
        requests
            .recv()
            .unwrap()
            .starts_with("GET /v1/usage?days=30 ")
    );
}

#[tokio::test]
async fn sync_is_on_only_when_the_server_says_so() {
    let password = Secret::new("pass");
    let (api, requests) = serve("200 OK", r#"{"sync":true}"#);
    api.sync_on(password.clone()).await.unwrap();
    let request = requests.recv().unwrap();
    assert!(request.starts_with("POST /v1/sync "), "{request}");
    assert!(request.ends_with(r#"{"password":"pass"}"#), "{request}");
    let error = api.sync_off().await.unwrap_err();
    assert!(matches!(error, ApiError::Answer(_)), "{error}");
    assert!(requests.recv().unwrap().starts_with("DELETE /v1/sync "));

    let (api, _requests) = serve("200 OK", r#"{"sync":false}"#);
    assert!(api.sync_on(password.clone()).await.is_err());
    api.sync_off().await.unwrap();
    let (api, _requests) = serve("409 Conflict", "pass");
    let error = api.sync_on(password).await.unwrap_err();
    assert!(matches!(error, ApiError::SyncElsewhere), "{error}");
}

#[test]
fn the_password_is_not_sent_in_the_clear() {
    let api = Api::new(&ClientConfig {
        server: "ws://192.0.2.1".to_string(),
        token: Secret::new("k"),
        ..ClientConfig::default()
    });
    let error = api.unwrap_err();
    assert!(matches!(error, ApiError::Clear(_)), "{error}");
}

#[tokio::test]
async fn refusals_are_told_apart_and_redirects_not_followed() {
    let (api, _requests) = serve("401 Unauthorized", "");
    assert!(matches!(api.me().await, Err(ApiError::KeyRefused)));
    let (api, _requests) = serve("404 Not Found", "");
    assert!(matches!(api.quota().await, Err(ApiError::NotOffered)));
    let (api, _requests) = serve("403 Forbidden", "admins only\nmore");
    let error = api.refresh_quota().await.unwrap_err();
    assert_eq!(error.to_string(), "refused: admins only");
    let (api, requests) = serve("302 Found", "");
    assert!(matches!(api.me().await, Err(ApiError::Status(_))));
    assert_eq!(requests.try_iter().count(), 1);
    let (api, _requests) = serve("200 OK", &" ".repeat(2 << 20));
    assert!(matches!(api.me().await, Err(ApiError::Answer(_))));
}

#[tokio::test]
async fn empty_or_reflected_identity_cannot_verify_an_api_key() {
    for invalid in [
        r#"{}"#,
        r#"{"user":"  "}"#,
        r#"{"user":"user-sub_k_secret"}"#,
    ] {
        let (api, _requests) = serve("200 OK", invalid);
        let error = api.me().await.expect_err("no verified identity");
        assert!(!error.to_string().contains("sub_k_secret"));
    }
}

#[tokio::test]
async fn verification_errors_never_echo_submitted_secrets() {
    for code in ["403 Forbidden", "500 Internal Server Error"] {
        let (api, _requests) = serve(code, "denied sub_k_secret and private_password");
        let verification = api.me().await.unwrap_err().to_string();
        let sync = api
            .sync_on(Secret::new("private_password"))
            .await
            .unwrap_err()
            .to_string();
        for message in [verification, sync] {
            assert!(!message.contains("sub_k_secret") && !message.contains("private_password"));
        }
    }
}

#[test]
fn remote_plaintext_credentials_are_refused_before_opening_any_connection() {
    for server in ["ws://192.0.2.1", "http://localhost.example.invalid"] {
        let config = ClientConfig {
            server: server.into(),
            token: Secret::new("never-sent"),
            ..ClientConfig::default()
        };
        assert!(matches!(Api::new(&config), Err(ApiError::Clear(_))));
    }
}
