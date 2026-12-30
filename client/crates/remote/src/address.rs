//! Where the server serves sessions.

use url::Url;

use crate::Error;

const SESSION_PATH: &str = "/v1/session";
const MACHINE_PATH: &str = "/v1/machine";

/// Turns the configured server into the address of its session endpoint. A
/// bare address (`wss://host`, or `https://host` as copied from a browser)
/// gets the session path; one that already has a path is used as given.
pub fn session_url(server: &str) -> Result<Url, Error> {
    let server = server.trim();
    let bad = |why: &str| Error::Setup(format!("server {server:?}: {why}"));
    let mut url = match Url::parse(server) {
        Ok(url) => url,
        Err(url::ParseError::EmptyHost) => return Err(bad("no host")),
        Err(url::ParseError::RelativeUrlWithoutBase) => {
            return Err(bad("want a wss:// (or ws://) address"));
        }
        Err(e) => return Err(bad(&e.to_string())),
    };
    // Not repeated in the message: it may hold a password.
    if !url.username().is_empty() || url.password().is_some() {
        return Err(Error::Setup(
            "server: want an address without a user name or password".into(),
        ));
    }
    let scheme = match url.scheme() {
        "ws" | "http" => "ws",
        "wss" | "https" => "wss",
        _ => return Err(bad("want a wss:// (or ws://) address")),
    };
    if url.set_scheme(scheme).is_err() || url.host_str().is_none_or(str::is_empty) {
        return Err(bad("no host"));
    }
    if url.path() == "/" {
        url.set_path(SESSION_PATH);
    }
    url.set_fragment(None);
    Ok(url)
}

/// The endpoint beside the session's where a machine is served
/// (`sub mcp serve`).
pub(crate) fn machine_url(server: &str) -> Result<Url, Error> {
    let mut url = session_url(server)?;
    let base = url.path();
    let base = base.strip_suffix(SESSION_PATH).unwrap_or(base).to_string();
    url.set_path(&(base + MACHINE_PATH));
    url.set_query(None);
    Ok(url)
}

#[cfg(test)]
mod tests {
    use super::session_url;

    /// Go: TestBareServerAddressReachesSessionEndpoint.
    #[test]
    fn bare_server_address_reaches_session_endpoint() {
        for (server, want) in [
            ("wss://host", "wss://host/v1/session"),
            (" https://host/ ", "wss://host/v1/session"),
            ("http://host:8443", "ws://host:8443/v1/session"),
            ("WSS://[::1]:8443", "wss://[::1]:8443/v1/session"),
            ("ws://127.0.0.1:1/v1/session", "ws://127.0.0.1:1/v1/session"),
            ("wss://host/sub/session", "wss://host/sub/session"),
        ] {
            assert_eq!(session_url(server).unwrap().as_str(), want);
        }
        for server in ["", "host", "host:8443", "ftp://host", "wss://"] {
            assert!(session_url(server).is_err(), "{server}");
        }
    }

    #[test]
    fn a_password_in_the_address_is_refused_and_not_repeated() {
        let e = session_url("wss://me:hunter2@host")
            .unwrap_err()
            .to_string();
        assert!(!e.contains("hunter2"), "{e}");
    }
}
