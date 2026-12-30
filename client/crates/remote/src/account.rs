//! The account calls of the command line: who an API key belongs to, and
//! `sub login`, the sign-in with the portal's login string. Asking the
//! person is the caller's: the prompt comes in as a function.

use std::io::{self, Write};
use std::path::Path;
use std::time::Duration;

use reqwest::{Method, StatusCode, redirect};
use sub_wire::Secret;
use sub_wire::config;
use sub_wire::login::Login;
use sub_wire::proto::MeResponse;
use url::{Host, Url};

use crate::address::session_url;
use crate::error::plain;

const SESSION_PATH: &str = "/v1/session";
const ME_PATH: &str = "/v1/me";

pub(crate) const NO_TOKEN: &str = "no API token: run `sub login` first";

/// The https address of `path` beside the session endpoint, for requests
/// that carry a key nobody verified yet: plain http only to this
/// machine.
pub fn secret_url(server: &str, path: &str) -> Result<Url, String> {
    let mut url = session_url(server).map_err(|e| e.to_string())?;
    let scheme = if url.scheme() == "wss" {
        "https"
    } else if loopback(&url) {
        "http"
    } else {
        return Err(format!(
            "server {server:?} is not TLS (ws://): refusing to send secrets; use wss://"
        ));
    };
    beside(&mut url, scheme, path)?;
    Ok(url)
}

/// `path` on the host and scheme the session dials: the key already goes
/// there, so reading the account adds no exposure.
fn account_url(server: &str, path: &str) -> Result<Url, String> {
    let mut url = session_url(server).map_err(|e| e.to_string())?;
    let scheme = if url.scheme() == "wss" {
        "https"
    } else {
        "http"
    };
    beside(&mut url, scheme, path)?;
    Ok(url)
}

fn beside(url: &mut Url, scheme: &str, path: &str) -> Result<(), String> {
    url.set_scheme(scheme)
        .map_err(|()| format!("server: cannot use {scheme}"))?;
    let base = url.path();
    let base = base.strip_suffix(SESSION_PATH).unwrap_or(base).to_string();
    url.set_path(&(base + path));
    url.set_query(None);
    url.set_fragment(None);
    Ok(())
}

fn loopback(url: &Url) -> bool {
    match url.host() {
        Some(Host::Domain(name)) => name == "localhost",
        Some(Host::Ipv4(ip)) => ip.is_loopback(),
        Some(Host::Ipv6(ip)) => ip.is_loopback(),
        None => false,
    }
}

/// An answer: its status line ("404 Not Found") and at most `cap` bytes of
/// its body.
pub(crate) struct Answer {
    pub status: StatusCode,
    pub body: Vec<u8>,
}

impl Answer {
    /// The body for a message: one trimmed text without control characters.
    pub fn text(&self) -> String {
        plain(String::from_utf8_lossy(&self.body).trim())
    }

    pub fn status_line(&self) -> String {
        self.status.to_string()
    }
}

/// Sends a request with the API key. Redirects are not followed: one could
/// take the key or the password elsewhere.
pub(crate) async fn call(
    method: Method,
    url: Url,
    token: &Secret,
    body: Option<Vec<u8>>,
    timeout: Duration,
    cap: usize,
) -> Result<Answer, String> {
    let mut builder = reqwest::Client::builder()
        .redirect(redirect::Policy::none())
        .timeout(timeout);
    if loopback(&url) {
        builder = builder.no_proxy();
    }
    let client = builder.build().map_err(connect_error)?;
    let mut request = client.request(method, url).bearer_auth(token.expose());
    if let Some(body) = body {
        request = request
            .header(reqwest::header::CONTENT_TYPE, "application/json")
            .body(body);
    }
    let mut response = request.send().await.map_err(connect_error)?;
    let status = response.status();
    let mut body = Vec::new();
    while let Some(chunk) = response.chunk().await.map_err(connect_error)? {
        let room = cap - body.len();
        body.extend_from_slice(&chunk[..chunk.len().min(room)]);
        if body.len() == cap {
            break;
        }
    }
    Ok(Answer { status, body })
}

/// The innermost cause says what went wrong: "Connection refused".
fn connect_error(error: reqwest::Error) -> String {
    if error.is_timeout() {
        return "the server did not answer in time".into();
    }
    let error = error.without_url();
    let mut text = error.to_string();
    let mut cause = std::error::Error::source(&error);
    while let Some(inner) = cause {
        text = inner.to_string();
        cause = inner.source();
    }
    format!("no connection to the server: {text}")
}

/// Why the account could not be read.
#[derive(Debug, PartialEq)]
pub enum AccountError {
    /// A server without `/v1/me` (an older sub2agentd).
    NoAccountData,
    Failed(String),
}

impl std::fmt::Display for AccountError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            AccountError::NoAccountData => f.write_str("this server does not report usage"),
            AccountError::Failed(why) => f.write_str(why),
        }
    }
}

/// `GET /v1/me`: who the key belongs to.
pub async fn fetch_me(server: &str, token: &Secret) -> Result<MeResponse, AccountError> {
    let failed = AccountError::Failed;
    if token.is_empty() {
        return Err(failed(NO_TOKEN.into()));
    }
    let url = account_url(server, ME_PATH).map_err(failed)?;
    let answer = call(
        Method::GET,
        url,
        token,
        None,
        Duration::from_secs(10),
        1 << 20,
    )
    .await
    .map_err(failed)?;
    match answer.status {
        // The body may echo credentials. Only a verified, nonempty user
        // name is eligible to appear in a sign-in confirmation.
        StatusCode::OK => {
            let me = sub_wire::json::from_slice::<MeResponse>(&answer.body)
                .map_err(|_| failed(format!("{ME_PATH}: invalid account data")))?;
            if me.user.trim().is_empty() || me.user.contains(token.expose()) {
                return Err(failed(format!("{ME_PATH}: missing account identity")));
            }
            Ok(me)
        }
        StatusCode::UNAUTHORIZED | StatusCode::FORBIDDEN => {
            Err(failed("the server refused the API token".into()))
        }
        StatusCode::NOT_FOUND => Err(AccountError::NoAccountData),
        _ => Err(failed(format!("{ME_PATH}: {}", answer.status_line()))),
    }
}

fn config_name(path: &Path) -> String {
    if path.as_os_str().is_empty() {
        return "your config file".into();
    }
    path.display().to_string()
}

/// `sub login`: asks for the login string of the portal, verifies its key
/// with its server, and only then writes both. A cancelled or refused
/// sign-in leaves the config as it was. `read_secret` does not echo on a
/// terminal.
pub async fn login(
    config_path: &Path,
    out: &mut dyn Write,
    read_secret: &mut dyn FnMut(&str) -> io::Result<String>,
) -> Result<(), String> {
    let old = config::read_client_file(config_path).map_err(|e| e.to_string())?;
    let pasted = read_secret("Login string from the portal (sublogin_...): ")
        .map_err(|e| format!("sign-in cancelled: {e}"))?;
    if pasted.trim().is_empty() {
        return Err("sign-in cancelled: no login string entered".into());
    }
    let Login { server, key } = Login::parse(&pasted).map_err(|e| e.to_string())?;
    secret_url(&server, ME_PATH)?;
    let me = match fetch_me(&server, &key).await {
        Ok(me) => me,
        Err(AccountError::NoAccountData) => {
            return Err(format!(
                "{server} cannot verify API keys. Check the server address and version. Nothing was saved."
            ));
        }
        Err(e) => return Err(format!("the key was not accepted, nothing was saved: {e}")),
    };
    // Verification may take seconds. Keep edits to other settings, but
    // never undo another sign-in.
    let mut current = config::read_client_file(config_path).map_err(|e| e.to_string())?;
    if current.server != old.server || current.token != old.token {
        return Err("the sign-in changed during verification: retry to switch accounts".into());
    }
    current.server = server.clone();
    current.token = key;
    current.transcript.sync = me.sync;
    config::write_client(config_path, &current).map_err(|e| e.to_string())?;
    let sync = if me.sync {
        "on: the server keeps this machine's sessions, encrypted"
    } else {
        "off (turn it on in /settings)"
    };
    writeln!(
        out,
        "Signed in to {server} as {}. Saved to {}.\nCloud sync is {sync}.",
        plain(&me.user),
        config_name(config_path)
    )
    .map_err(|e| e.to_string())
}

#[cfg(test)]
mod tests {
    use super::*;

    /// `sub login` sends a key: never over plain ws:// to another host.
    #[test]
    fn login_refuses_plaintext_remote_server() {
        for (server, want) in [
            ("wss://gw.example.com", "https://gw.example.com/v1/me"),
            (
                "wss://gw.example.com/prefix/v1/session",
                "https://gw.example.com/prefix/v1/me",
            ),
            ("ws://127.0.0.1:8080", "http://127.0.0.1:8080/v1/me"),
            (
                "ws://localhost:8080/v1/session",
                "http://localhost:8080/v1/me",
            ),
            ("ws://gw.example.com", ""),
            ("ws://10.0.0.2:8080", ""),
            ("http://localhost.evil.com", ""),
        ] {
            let got = secret_url(server, ME_PATH);
            match (want, got) {
                ("", Err(e)) => assert!(e.contains("not TLS"), "{server}: {e}"),
                ("", Ok(url)) => panic!("{server}: sent the key to {url}"),
                (want, got) => assert_eq!(got.unwrap().as_str(), want, "{server}"),
            }
        }
    }

    #[tokio::test]
    async fn login_does_not_send_the_key_to_an_insecure_remote_host() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.toml");
        let login = Login {
            server: "http://example.invalid".into(),
            key: Secret::new("sub_k_secret"),
        };
        let text = login.to_text().unwrap();
        let mut read = |_: &str| Ok(text.expose().to_string());
        let error = super::login(&path, &mut Vec::new(), &mut read)
            .await
            .unwrap_err();
        assert!(error.contains("not TLS"), "{error}");
        assert!(!error.contains("sub_k_secret"), "{error}");
        assert!(!path.exists());
    }

    #[test]
    fn account_calls_go_where_the_session_does() {
        for (server, want) in [
            ("ws://gw.example.com", "http://gw.example.com/v1/me"),
            (
                "https://gw.example.com/p/v1/session?x=1",
                "https://gw.example.com/p/v1/me",
            ),
        ] {
            assert_eq!(account_url(server, ME_PATH).unwrap().as_str(), want);
        }
    }
}
