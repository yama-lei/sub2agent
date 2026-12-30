//! `GET /v1/me` and `GET /v1/usage`, answered for the API key's owner only.

use serde::{Deserialize, Serialize};

use super::empty;
use crate::Secret;

pub const ME_PATH: &str = "/v1/me";
/// Cloud sync of the key that authenticates the request: `POST`
/// [`SyncRequest`] turns it on, `DELETE` off. Both answer [`SyncResponse`].
pub const SYNC_PATH: &str = "/v1/sync";
pub const USAGE_PATH: &str = "/v1/usage";
/// The limit of `GET /v1/usage?days=N`.
pub const USAGE_MAX_DAYS: u32 = 90;
pub const USAGE_DEFAULT_DAYS: u32 = 7;

#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct MeResponse {
    pub user: String,
    #[serde(skip_serializing_if = "empty")]
    pub email: String,
    pub admin: bool,
    /// This key opens the user's transcript archive.
    #[serde(skip_serializing_if = "empty")]
    pub sync: bool,
    /// 0 means no limit.
    pub daily_budget_usd: f64,
    pub spent_today_usd: f64,
    /// When today began (UTC, unix seconds): budgets reset then.
    pub day_start: i64,
    pub agents: Vec<AgentStatus>,
}

/// Proves with the portal password that the key may open the archive.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct SyncRequest {
    pub password: Secret,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct SyncResponse {
    pub sync: bool,
}

/// Whether the key may run an agent, and whether an account is ready for it.
/// `ready` is never true without `allowed`.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct AgentStatus {
    pub name: String,
    pub allowed: bool,
    pub ready: bool,
    /// Older gateways report PTY readiness only.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub acp: Option<bool>,
}

/// One UTC day. The counts are repeated in [`UsageModel`] because serde's
/// `flatten` reads them by other rules than Go.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct UsageDay {
    /// YYYY-MM-DD.
    pub date: String,
    pub turns: i64,
    pub input_tokens: i64,
    pub output_tokens: i64,
    pub cache_read: i64,
    pub cache_create: i64,
    pub cost_usd: f64,
}

/// The total for one agent and model over the whole range.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct UsageModel {
    pub agent: String,
    pub model: String,
    pub turns: i64,
    pub input_tokens: i64,
    pub output_tokens: i64,
    pub cache_read: i64,
    pub cache_create: i64,
    pub cost_usd: f64,
}

/// Every day from `since` to today, oldest first and zero-filled, and
/// per-model totals, costliest first.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct UsageResponse {
    pub since: i64,
    pub days: Vec<UsageDay>,
    pub models: Vec<UsageModel>,
}
