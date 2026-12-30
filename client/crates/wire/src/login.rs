//! The login string the portal gives with a new key: one line that holds
//! everything `sub login` needs.

use std::fmt;

use base64::Engine as _;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use serde::{Deserialize, Serialize};

use crate::Secret;
use crate::config::valid_server;

/// What every login string starts with.
pub const PREFIX: &str = "sublogin_";

/// The server to use and the API key to use there. As text it is
/// [`PREFIX`] and the unpadded base64url of this as JSON.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Login {
    pub server: String,
    pub key: Secret,
}

/// Never quotes what was pasted: it may be a key.
#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
#[error(
    "not a login string: copy the whole line that starts with {PREFIX} from the portal's API keys"
)]
pub struct BadLogin;

impl Login {
    /// Reads a pasted login string. Terminals and chat programs may break
    /// or indent a long line, so white space in it does not count.
    pub fn parse(text: &str) -> Result<Self, BadLogin> {
        let text: String = text.split_whitespace().collect();
        let data = text.strip_prefix(PREFIX).ok_or(BadLogin)?;
        let json = URL_SAFE_NO_PAD.decode(data).map_err(|_| BadLogin)?;
        let login: Login = serde_json::from_slice(&json).map_err(|_| BadLogin)?;
        let key = login.key.expose();
        if key.is_empty() || !key.bytes().all(|b| b.is_ascii_graphic()) {
            return Err(BadLogin);
        }
        valid_server(&login.server).map_err(|_| BadLogin)?;
        Ok(login)
    }

    /// The text [`Login::parse`] reads, as the portal writes it.
    pub fn to_text(&self) -> Result<Secret, fmt::Error> {
        let json = serde_json::to_vec(self).map_err(|_| fmt::Error)?;
        Ok(Secret::new(format!(
            "{PREFIX}{}",
            URL_SAFE_NO_PAD.encode(json)
        )))
    }
}
