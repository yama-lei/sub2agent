//! Earlier conversations as a list to choose from.

use std::path::PathBuf;

use acp_client::{AcpError, AgentConnection, schema as acp};
use chrono::{DateTime, Local, Utc};
use sub_wire::acp::META_LEAVING;

use crate::page::{Action, Reply};
use crate::picker::{Item, Picker};

/// A folder with more conversations than this shows the newest ones.
const MOST: usize = 1000;
const EMPTY: &str = "No earlier conversations in this folder";

/// How the first conversation, or the next one, comes about.
#[derive(Debug, Clone, PartialEq)]
pub enum Start {
    New,
    /// The newest one of this folder.
    Continue,
    /// By id or title; `None` asks.
    Resume(Option<String>),
    /// One from the agent's list.
    Reopen(Box<acp::SessionInfo>),
}

/// Host list metadata is for display. An action always checks the
/// generation again when loading a live session.
pub fn agent_id(info: &acp::SessionInfo) -> Option<&str> {
    info.meta.as_ref()?.get("com.subagent/agentId")?.as_str()
}

fn status(info: &acp::SessionInfo) -> Option<&serde_json::Value> {
    info.meta.as_ref()?.get("com.subagent/status")
}

pub fn generation(info: &acp::SessionInfo) -> Option<&str> {
    let status = status(info)?;
    // The Host still holds a session that lost its agent.
    let held = ["live", "interrupted", "recovering"];
    if !held.contains(&status.get("runtime")?.as_str()?) {
        return None;
    }
    status.get("generation")?.as_str().filter(|g| !g.is_empty())
}

pub fn background(info: &acp::SessionInfo) -> bool {
    status(info).and_then(|s| s["background"].as_bool()) == Some(true)
}

fn flag(info: &acp::SessionInfo, key: &str) -> bool {
    let meta = info.meta.as_ref();
    meta.and_then(|m| m.get(key)?.as_bool()) == Some(true)
}

/// Made by the agent's own program and never opened here.
pub fn native(info: &acp::SessionInfo) -> bool {
    flag(info, "com.subagent/native")
}

/// Another program may have it open, and nothing keeps the two apart.
pub fn open_elsewhere(info: &acp::SessionInfo) -> bool {
    flag(info, "com.subagent/openElsewhere")
}

pub fn has_turn(info: &acp::SessionInfo) -> bool {
    status(info).is_some_and(|s| {
        s.get("lastOutcome").is_some()
            || matches!(s["activity"].as_str(), Some("running" | "waiting"))
    })
}

/// Stable activity for machine-readable output, separate from placement.
pub fn state_label(info: &acp::SessionInfo) -> &'static str {
    let Some(s) = status(info) else {
        return "";
    };
    match s["runtime"].as_str() {
        Some("starting") => "starting",
        Some("recovering") => "reconnecting",
        Some("live") => match s["activity"].as_str() {
            Some("running") => "running",
            Some("waiting") => "waiting",
            _ => "idle",
        },
        // An agent that is gone says nothing about how the turn ended.
        _ => match s["lastOutcome"].as_str() {
            Some("end_turn") => "completed",
            Some("failed") => "failed",
            Some("interrupted" | "cancelled") => "interrupted",
            _ if s["runtime"] == "interrupted" => "interrupted",
            _ => "history",
        },
    }
}

pub fn state(info: &acp::SessionInfo) -> String {
    let label = state_label(info);
    if open_elsewhere(info) {
        format!("{label}, may be open elsewhere")
    } else if background(info) {
        format!("{label}, in background")
    } else {
        label.to_owned()
    }
}

fn detail(info: &acp::SessionInfo) -> String {
    [
        state(info),
        agent_id(info).unwrap_or_default().to_owned(),
        time(info).map(ago).unwrap_or_default(),
    ]
    .into_iter()
    .filter(|s| !s.is_empty())
    .collect::<Vec<_>>()
    .join(" · ")
}

/// The conversations of a folder, newest first as far as times are known.
pub async fn list(
    connection: &AgentConnection,
    cwd: PathBuf,
) -> Result<Vec<acp::SessionInfo>, AcpError> {
    let mut found: Vec<acp::SessionInfo> = Vec::new();
    let mut request = acp::ListSessionsRequest::new().cwd(cwd.clone());
    loop {
        let response = connection.list_sessions(request).await?;
        let before = found.len();
        found.extend(response.sessions);
        // An agent that repeats an empty page would keep us here for ever.
        if found.len() >= MOST || found.len() == before {
            break;
        }
        let Some(cursor) = response.next_cursor else {
            break;
        };
        request = acp::ListSessionsRequest::new()
            .cwd(cwd.clone())
            .cursor(cursor);
    }
    // Not every agent filters.
    found.retain(|session| session.cwd == cwd);
    found.sort_by_key(|session| std::cmp::Reverse(time(session)));
    found.truncate(MOST);
    Ok(found)
}

fn time(session: &acp::SessionInfo) -> Option<DateTime<Utc>> {
    let text = session.updated_at.as_deref()?;
    DateTime::parse_from_rfc3339(text).ok().map(|t| t.to_utc())
}

/// The one that `wanted` names by its id or, if only one has it, its title.
pub fn find<'a>(sessions: &'a [acp::SessionInfo], wanted: &str) -> Option<&'a acp::SessionInfo> {
    if let Some(found) = sessions.iter().find(|s| *s.session_id.0 == *wanted) {
        return Some(found);
    }
    let mut named = sessions.iter().filter(|s| {
        s.title
            .as_deref()
            .is_some_and(|title| title.trim().eq_ignore_ascii_case(wanted))
    });
    named.next().filter(|_| named.next().is_none())
}

pub fn picker(can_delete: bool, filter: &str) -> Picker {
    let picker = Picker::new("Resume a conversation", "resume", Vec::new())
        .note("Loading…")
        .filtered(filter);
    if !can_delete {
        return picker;
    }
    picker.removing(|item| match &item.action {
        Action::Reopen(session) if !item.current => {
            Some(Action::Delete(session.session_id.clone()))
        }
        _ => None,
    })
}

pub fn items(sessions: Vec<acp::SessionInfo>, current: Option<&acp::SessionId>) -> Vec<Item> {
    sessions
        .into_iter()
        .map(|session| Item {
            label: match session.title.as_deref().map(str::trim) {
                Some(title) if !title.is_empty() => title.to_string(),
                _ => format!("Untitled {}", session.session_id),
            },
            detail: detail(&session),
            hidden: session.session_id.to_string(),
            current: current == Some(&session.session_id),
            action: Action::Reopen(Box::new(session)),
        })
        .collect()
}

pub fn answer(picker: &mut Picker, reply: Reply, current: Option<&acp::SessionId>) {
    match reply {
        Reply::Sessions(Ok(sessions)) => picker.fill(items(sessions, current), EMPTY),
        Reply::Sessions(Err(error)) => {
            picker.fail(format!("The conversations could not be listed: {error}"));
        }
        Reply::Deleted(id, Ok(())) => picker.drop_items(
            |action| matches!(action, Action::Reopen(session) if session.session_id == id),
        ),
        Reply::Deleted(_, Err(error)) => picker.fail(format!("It was not deleted: {error}")),
        _ => {}
    }
}

fn ago(time: DateTime<Utc>) -> String {
    let minutes = (Utc::now() - time).num_minutes();
    match minutes {
        ..1 => "just now".to_string(),
        1..60 => format!("{minutes}m ago"),
        60..1440 => format!("{}h ago", minutes / 60),
        1440..10080 => format!("{}d ago", minutes / 1440),
        _ => time.with_timezone(&Local).format("%Y-%m-%d").to_string(),
    }
}

pub(crate) fn rank(info: &acp::SessionInfo) -> u8 {
    match status(info).and_then(|s| s["activity"].as_str()) {
        Some("waiting") => 0,
        Some("running") => 1,
        _ if generation(info).is_some() => 2,
        _ => 3,
    }
}

pub(crate) fn load_request(
    info: &acp::SessionInfo,
    cwd: PathBuf,
    dirs: Vec<PathBuf>,
    host: bool,
    leaving: Option<&acp::SessionId>,
) -> acp::LoadSessionRequest {
    let mut request =
        acp::LoadSessionRequest::new(info.session_id.clone(), cwd).additional_directories(dirs);
    if host {
        let mut meta = leaving_meta(leaving).unwrap_or_default();
        if let Some(generation) = generation(info) {
            meta.insert("com.subagent/generation".into(), generation.into());
        }
        request.meta = Some(meta).filter(|m| !m.is_empty());
    }
    request
}

/// Tells the Host which conversation this client leaves for the new one,
/// whose agent may need the old one's account.
pub(crate) fn leaving_meta(leaving: Option<&acp::SessionId>) -> Option<acp::Meta> {
    let id = leaving?.to_string();
    Some(
        [(META_LEAVING.to_string(), id.into())]
            .into_iter()
            .collect(),
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    fn session(id: &str, title: &str) -> acp::SessionInfo {
        acp::SessionInfo::new(id.to_string(), "/w").title(title.to_string())
    }

    #[test]
    fn a_title_must_be_the_only_one_of_its_kind() {
        let all = [
            session("a", "One"),
            session("b", "Two"),
            session("c", "two"),
            session("Two", "x"),
        ];
        let id = |text| find(&all, text).map(|s| s.session_id.to_string());
        assert_eq!(id("one").as_deref(), Some("a"));
        assert_eq!(id("two"), None);
        assert_eq!(id("Two").as_deref(), Some("Two"), "ids go first");
    }

    #[test]
    fn a_finished_conversation_without_its_agent_was_not_interrupted() {
        for (outcome, label) in [("end_turn", "completed"), ("interrupted", "interrupted")] {
            let meta = serde_json::json!({"com.subagent/status":
                {"runtime": "interrupted", "activity": "idle", "lastOutcome": outcome}});
            let info = session("a", "One").meta(meta.as_object().cloned());
            assert_eq!(state_label(&info), label);
        }
    }

    #[test]
    fn a_session_that_may_be_open_elsewhere_says_so() {
        let mut info = session("a", "One");
        assert!(!native(&info) && !open_elsewhere(&info));
        let meta = serde_json::json!({
            "com.subagent/native": true,
            "com.subagent/openElsewhere": true,
            "com.subagent/status": { "runtime": "unloaded", "lastOutcome": "history" },
        });
        info.meta = meta.as_object().cloned();
        assert!(native(&info) && open_elsewhere(&info));
        assert_eq!(state(&info), "history, may be open elsewhere");
        assert_eq!(generation(&info), None);
    }
}
