//! What the server answers over plain HTTPS for an API key: the account, its
//! usage and quota, and its cloud sync.

use std::error::Error as _;
use std::net::IpAddr;
use std::time::Duration;

use reqwest::header::CONTENT_TYPE;
use reqwest::{Method, StatusCode, redirect};
use serde::Serialize;
use serde::de::DeserializeOwned;
use sub_wire::Secret;
use sub_wire::config::{self, ClientConfig};
use sub_wire::proto::{
    ME_PATH, MeResponse, QUOTA_PATH, QUOTA_REFRESH_PATH, QuotaRefreshRequest, QuotaResponse,
    SYNC_PATH, SyncRequest, SyncResponse, USAGE_PATH, UsageResponse,
};

const SESSION_PATH: &str = "/v1/session";
const MAX_ANSWER: usize = 1 << 20;
const READ: Duration = Duration::from_secs(10);
/// The server checks the password slowly on purpose.
const SIGN_IN: Duration = Duration::from_secs(60);
/// Every account is read with its agent's own CLI.
const REFRESH: Duration = Duration::from_secs(4 * 60);

#[derive(Debug, thiserror::Error)]
pub enum ApiError {
    #[error("no server is set")]
    NoServer,
    #[error("no API key is set")]
    NoKey,
    #[error("{0}")]
    Address(String),
    #[error("{0} is not https: credentials would be sent in the clear")]
    Clear(String),
    #[error("{0}")]
    Connect(String),
    #[error("the server refused the API key")]
    KeyRefused,
    #[error("refused: {0}")]
    Refused(String),
    /// The password was reset; the archive is still locked with the old one.
    #[error(
        "your password was reset: turn cloud sync on with the new one on a device that already syncs first"
    )]
    SyncElsewhere,
    /// An older server, or one that keeps no such data.
    #[error("this server does not offer it")]
    NotOffered,
    #[error("the server answered {0}")]
    Status(String),
    #[error("the server's answer makes no sense: {0}")]
    Answer(String),
}

/// A server and the key to use there.
#[derive(Debug, Clone)]
pub struct Api {
    /// Without a slash at the end.
    base: String,
    loopback: bool,
    token: Secret,
}

impl Api {
    pub fn new(config: &ClientConfig) -> Result<Self, ApiError> {
        let server = config.server.trim();
        if server.is_empty() {
            return Err(ApiError::NoServer);
        }
        config::valid_server(server).map_err(|e| ApiError::Address(e.to_string()))?;
        if config.token.is_empty() {
            return Err(ApiError::NoKey);
        }
        let (scheme, rest) = server.split_once("://").unwrap_or_default();
        let scheme = match scheme.to_ascii_lowercase().as_str() {
            "https" | "wss" => "https",
            _ => "http",
        };
        let rest = rest.trim_end_matches('/');
        let rest = rest.strip_suffix(SESSION_PATH).unwrap_or(rest);
        let loopback = is_loopback(rest.split('/').next().unwrap_or_default());
        if !loopback && scheme != "https" {
            return Err(ApiError::Clear(server.into()));
        }
        Ok(Self {
            base: format!("{scheme}://{rest}"),
            loopback,
            token: config.token.clone(),
        })
    }

    /// Who the key belongs to, today's spending and the agents it may run.
    pub async fn me(&self) -> Result<MeResponse, ApiError> {
        // As for `sub init`, a successful HTTP response alone cannot verify a key.
        let me: MeResponse = self.call::<(), _>(Method::GET, ME_PATH, None, READ).await?;
        if me.user.trim().is_empty() || me.user.contains(self.token.expose()) {
            return Err(ApiError::Answer("missing account identity".into()));
        }
        Ok(me)
    }

    pub async fn usage(&self, days: u32) -> Result<UsageResponse, ApiError> {
        let path = format!("{USAGE_PATH}?days={days}");
        self.call::<(), _>(Method::GET, &path, None, READ).await
    }

    /// The last quota reading of the accounts behind the key's agents.
    pub async fn quota(&self) -> Result<QuotaResponse, ApiError> {
        self.call::<(), _>(Method::GET, QUOTA_PATH, None, READ)
            .await
    }

    /// Has the server read every account's quota now; for admins only.
    pub async fn refresh_quota(&self) -> Result<QuotaResponse, ApiError> {
        let all = QuotaRefreshRequest::default();
        self.call(Method::POST, QUOTA_REFRESH_PATH, Some(&all), REFRESH)
            .await
    }

    /// Turns cloud sync on for the key, with the password of the portal.
    pub async fn sync_on(&self, password: Secret) -> Result<(), ApiError> {
        let request = SyncRequest { password };
        let answer: SyncResponse = self
            .call(Method::POST, SYNC_PATH, Some(&request), SIGN_IN)
            .await?;
        if !answer.sync {
            return Err(ApiError::Answer("sync is still off".into()));
        }
        Ok(())
    }

    /// Turns it off: the key no longer opens the archive.
    pub async fn sync_off(&self) -> Result<(), ApiError> {
        let answer: SyncResponse = self
            .call::<(), _>(Method::DELETE, SYNC_PATH, None, READ)
            .await?;
        if answer.sync {
            return Err(ApiError::Answer("sync is still on".into()));
        }
        Ok(())
    }

    async fn call<B: Serialize, T: DeserializeOwned>(
        &self,
        method: Method,
        path: &str,
        body: Option<&B>,
        timeout: Duration,
    ) -> Result<T, ApiError> {
        // A redirect could carry the key or the password somewhere else.
        let mut builder = reqwest::Client::builder()
            .redirect(redirect::Policy::none())
            .timeout(timeout);
        if self.loopback {
            builder = builder.no_proxy();
        }
        let client = builder.build().map_err(connect_error)?;
        let mut request = client
            .request(method, format!("{}{path}", self.base))
            .bearer_auth(self.token.expose());
        if let Some(body) = body {
            let body = serde_json::to_vec(body).map_err(|e| ApiError::Answer(e.to_string()))?;
            request = request.header(CONTENT_TYPE, "application/json").body(body);
        }
        let mut response = request.send().await.map_err(connect_error)?;
        let status = response.status();
        let mut answer = Vec::new();
        while let Some(chunk) = response.chunk().await.map_err(connect_error)? {
            if answer.len() + chunk.len() > MAX_ANSWER {
                return Err(ApiError::Answer("it is too long".to_string()));
            }
            answer.extend_from_slice(&chunk);
        }
        match status {
            // The parser's message may quote the answer, which may be a key.
            StatusCode::OK => serde_json::from_slice(&answer).map_err(|e| {
                ApiError::Answer(format!(
                    "not the expected JSON (line {}, column {})",
                    e.line(),
                    e.column()
                ))
            }),
            StatusCode::UNAUTHORIZED => Err(ApiError::KeyRefused),
            StatusCode::NOT_FOUND => Err(ApiError::NotOffered),
            // Sign-in responses may quote the password or the entire key.
            StatusCode::FORBIDDEN if path == ME_PATH => Err(ApiError::KeyRefused),
            StatusCode::CONFLICT if path == SYNC_PATH => Err(ApiError::SyncElsewhere),
            StatusCode::FORBIDDEN if path == SYNC_PATH => {
                Err(ApiError::Refused("invalid password".into()))
            }
            _ if matches!(path, ME_PATH | SYNC_PATH) => Err(ApiError::Status(status.to_string())),
            StatusCode::FORBIDDEN => Err(ApiError::Refused(first_line(&answer))),
            _ => Err(ApiError::Status(
                format!("{status}: {}", first_line(&answer))
                    .trim_end_matches([':', ' '])
                    .to_string(),
            )),
        }
    }
}

fn is_loopback(authority: &str) -> bool {
    let host = match authority.strip_prefix('[') {
        Some(v6) => v6.split(']').next().unwrap_or_default(),
        None => authority.split(':').next().unwrap_or_default(),
    };
    host.eq_ignore_ascii_case("localhost")
        || host.parse::<IpAddr>().is_ok_and(|ip| ip.is_loopback())
}

fn first_line(answer: &[u8]) -> String {
    let text = String::from_utf8_lossy(answer);
    let line = text.trim().lines().next().unwrap_or_default();
    line.chars().take(200).collect()
}

/// The innermost cause says what went wrong: "Connection refused".
fn connect_error(error: reqwest::Error) -> ApiError {
    if error.is_timeout() {
        return ApiError::Connect("the server did not answer in time".to_string());
    }
    let error = error.without_url();
    let mut cause = error.source();
    let mut text = error.to_string();
    while let Some(inner) = cause {
        text = inner.to_string();
        cause = inner.source();
    }
    ApiError::Connect(format!("no connection to the server: {text}"))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn api(server: &str) -> Result<Api, ApiError> {
        Api::new(&ClientConfig {
            server: server.to_string(),
            token: Secret::new("k"),
            ..ClientConfig::default()
        })
    }

    #[test]
    fn requests_go_to_the_host_of_the_session_address() {
        for (server, base) in [
            ("wss://host", "https://host"),
            ("https://host:8443/", "https://host:8443"),
            ("WS://127.0.0.1:1/v1/session", "http://127.0.0.1:1"),
            ("https://host/sub/v1/session", "https://host/sub"),
        ] {
            assert_eq!(api(server).unwrap().base, base);
        }
        assert!(matches!(api(" "), Err(ApiError::NoServer)));
        assert!(matches!(api("ftp://host"), Err(ApiError::Address(_))));
    }

    #[test]
    fn only_this_machine_is_loopback() {
        for host in ["localhost:1", "127.0.0.1", "[::1]:8"] {
            assert!(is_loopback(host), "{host}");
        }
        for host in ["localhost.evil.com", "10.0.0.1", "127.0.0.1.evil.com"] {
            assert!(!is_loopback(host), "{host}");
        }
    }
}
