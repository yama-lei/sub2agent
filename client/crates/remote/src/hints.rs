//! What a person reads when a session cannot start: each message says what
//! is wrong and the command that fixes it.

use std::path::Path;

use sub_wire::config::ClientConfig;
use url::Url;

use crate::Error;
use crate::dial::Failure;

fn file_name(config: Option<&Path>) -> String {
    match config {
        Some(path) => path.display().to_string(),
        None => "your config file".into(),
    }
}

/// Fails before anything is sent when no API key is set: the server always
/// wants one, and the built-in loopback address only makes sense on the
/// server's own host. `path` is the config file to name.
pub fn check_configured(config: &ClientConfig, path: Option<&Path>) -> Result<(), Error> {
    if !config.token.expose().trim().is_empty() {
        return Ok(());
    }
    Err(Error::Setup(format!(
        "not set up yet: {} has no API key.
  Sign in to your sub2agent portal and run the install command it shows, or run:
    sub init --server https://<your server> --token sub_k_...
  (SUB2AGENT_SERVER and SUB2AGENT_TOKEN also work.)",
        file_name(path)
    )))
}

pub(crate) fn explain_dial(
    failure: &Failure,
    url: &Url,
    proxy: Option<&Url>,
    config: Option<&Path>,
) -> Error {
    let file = file_name(config);
    let status = match failure {
        Failure::Status(status) => Some(*status),
        _ => None,
    };
    let mut reason = match failure {
        Failure::Status(status @ (401 | 403)) => {
            let message = format!(
                "the server at {url} rejected the API key (HTTP {status}).
  The key may be mistyped, revoked or expired. Get a new one from your portal, then:
    sub init --token sub_k_..."
            );
            return Error::Dial {
                status: Some(*status),
                message,
                down: false,
            };
        }
        Failure::Status(404) => {
            let message = format!(
                "{url} has no sub2agent gateway (HTTP 404).
  Check the \"server\" address in {file}; set it with:
    sub init --server https://<your server>"
            );
            return Error::Dial {
                status,
                message,
                down: false,
            };
        }
        Failure::Status(code @ 500..) => {
            let message = format!(
                "the server at {url} is not answering (HTTP {code}): it or the proxy in front of it is down.
  Try again shortly; if it persists, tell whoever runs the server."
            );
            return Error::Dial {
                status,
                message,
                down: true,
            };
        }
        Failure::Status(code) => {
            let message = format!("connect {url} (HTTP {code}): it does not serve WebSockets");
            return Error::Dial {
                status,
                message,
                down: false,
            };
        }
        Failure::Untrusted(why) => {
            let message = format!(
                "cannot trust the server at {url}: {why}.
  Check the \"server\" address in {file}, or that no proxy is intercepting TLS."
            );
            return Error::Dial {
                status,
                message,
                down: false,
            };
        }
        Failure::UnknownHost(host) => format!("no such host {host}"),
        Failure::TimedOut => "timed out".into(),
        Failure::Other(why) => why.clone(),
    };
    let mut direct = String::new();
    if let Some(proxy) = proxy {
        let mut proxy = proxy.clone();
        let hidden = proxy
            .set_username("")
            .and_then(|()| proxy.set_password(None));
        let name = match hidden {
            Ok(()) => proxy.as_str().trim_end_matches('/'),
            Err(()) => "from the environment",
        };
        reason += &format!(", through proxy {name}");
        direct = format!(
            "
  The connection went through the proxy from HTTPS_PROXY/ALL_PROXY; to go direct:
    NO_PROXY={} sub ...",
            url.host_str().unwrap_or_default()
        );
    }
    let message = format!(
        "cannot reach the server at {url} ({reason}).
  Is the address right? It is \"server\" in {file}; change it with:
    sub init --server https://<your server>
  If it is right, the server is down or a network, proxy or firewall is in the way.{direct}"
    );
    Error::Dial {
        status,
        message,
        down: true,
    }
}
