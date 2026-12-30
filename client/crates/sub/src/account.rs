//! `sub account`: the account behind the key, its usage and quota, as JSON
//! for other programs such as the Herdr page. They need not read the key.

use std::io::Write as _;
use std::path::PathBuf;

use clap::Args;
use serde_json::{Map, Value, json};
use sub_api::{Api, ApiError};
use sub_wire::config;
use sub_wire::proto::{USAGE_DEFAULT_DAYS, USAGE_MAX_DAYS};

#[derive(Args)]
pub struct AccountArgs {
    /// Path to config.toml
    #[arg(long)]
    config: Option<PathBuf>,
    /// Days of usage, today included
    #[arg(long, default_value_t = USAGE_DEFAULT_DAYS,
        value_parser = clap::value_parser!(u32).range(1..=i64::from(USAGE_MAX_DAYS)))]
    days: u32,
    /// Have the server read every account's quota first; for admins only
    #[arg(long)]
    refresh_quota: bool,
}

/// Prints one object. What could not be read is null, with the reason under
/// its name in `errors`.
pub async fn run(args: AccountArgs) -> anyhow::Result<()> {
    let path = std::path::absolute(crate::local::config_path(args.config)?)?;
    let config = config::load_client(&path)?;
    let mut errors = Map::new();
    let mut signed_in = false;
    let (mut me, mut usage, mut quota) = (Value::Null, Value::Null, Value::Null);
    match Api::new(&config) {
        Ok(api) => {
            let read_quota = async {
                if args.refresh_quota {
                    api.refresh_quota().await
                } else {
                    api.quota().await
                }
            };
            let read = tokio::join!(api.me(), api.usage(args.days), read_quota);
            signed_in = !matches!(read.0, Err(ApiError::KeyRefused));
            me = keep("me", read.0, &mut errors);
            usage = keep("usage", read.1, &mut errors);
            quota = keep("quota", read.2, &mut errors);
        }
        // Nothing is wrong, there is just no sign-in yet.
        Err(ApiError::NoServer | ApiError::NoKey) => {}
        Err(error) => {
            errors.insert("me".into(), error.to_string().into());
        }
    }
    let answer = json!({
        "config": path.display().to_string(),
        "server": config.server,
        "signed_in": signed_in,
        "me": me,
        "usage": usage,
        "quota": quota,
        "errors": errors,
    });
    writeln!(std::io::stdout(), "{answer}")?;
    Ok(())
}

fn keep<T: serde::Serialize>(
    name: &str,
    read: Result<T, ApiError>,
    errors: &mut Map<String, Value>,
) -> Value {
    let value = read
        .map_err(|e| e.to_string())
        .and_then(|value| serde_json::to_value(value).map_err(|e| e.to_string()));
    value.unwrap_or_else(|error| {
        errors.insert(name.into(), error.into());
        Value::Null
    })
}
