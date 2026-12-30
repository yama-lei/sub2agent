//! What the configured server says about the API key, read in the
//! background with a short wait: for `/agent` and `/status`.

use std::time::Duration;

use sub_api::{Api, ApiError};
use sub_wire::config;
use sub_wire::proto::MeResponse;

/// The server as config.toml names it, and its answer.
pub struct Reading {
    pub address: String,
    pub me: Result<MeResponse, ApiError>,
}

/// Reads config.toml anew, since `/settings` or `sub login` may have
/// changed it, then asks the server who the key belongs to.
pub async fn read(wait: Duration) -> Result<Reading, String> {
    let path = config::default_client_path().map_err(|e| e.to_string())?;
    let loaded = tokio::task::spawn_blocking(move || config::load_client(&path)).await;
    let config = match loaded {
        Ok(Ok(config)) => config,
        Ok(Err(e)) => return Err(e.to_string()),
        Err(e) => return Err(e.to_string()),
    };
    let me = match Api::new(&config) {
        Ok(api) => match tokio::time::timeout(wait, api.me()).await {
            Ok(me) => me,
            Err(_) => Err(ApiError::Connect(
                "the server did not answer in time".to_string(),
            )),
        },
        Err(e) => Err(e),
    };
    Ok(Reading {
        address: config.server.trim().to_string(),
        me,
    })
}

/// Why the server's agents cannot be listed, with what helps.
pub fn why(error: &ApiError) -> String {
    match error {
        ApiError::NoServer => "no server is set (sub login)".to_string(),
        ApiError::NoKey => "no API key is set (sub login)".to_string(),
        error => crate::choices::one_line(&error.to_string()),
    }
}
