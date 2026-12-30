//! Conversations the agents' own programs left on this machine, so that
//! they can go on here (spec §13.19). The files are only read.

use std::fs::File;
use std::io::{Read, Seek, SeekFrom};
use std::path::{Path, PathBuf};
use std::time::{Duration, SystemTime};

use serde_json::Value;

use crate::ids::valid_session_id;
use crate::locate::{Access, Last, locate};
use crate::transcript::{claude_project_key, history_files, native_meta};

/// How much of a file's start and end is searched for its title.
const HEAD: u64 = 256 << 10;
const TAIL: u64 = 64 << 10;
const TITLE_CHARS: usize = 80;
/// A file changed this recently may still be written to.
const RECENT: Duration = Duration::from_secs(120);

/// One conversation of an agent's own program.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct NativeSession {
    /// The agent's own id for it.
    pub id: String,
    pub path: PathBuf,
    /// Empty when it could not be read.
    pub title: String,
    pub changed: SystemTime,
    /// Another program may have it open.
    pub open: bool,
}

/// The folder below `home` where `agent` keeps its files; `None` when its
/// conversations cannot be read from files.
pub fn native_root(home: &Path, agent: &str) -> Option<PathBuf> {
    matches!(agent, "claude" | "codex" | "pi" | "omp").then(|| home.join(format!(".{agent}")))
}

/// The `limit` conversations last changed that `agent` had in exactly
/// `cwd`, newest first. Those nobody typed in are left out.
pub fn native_sessions(root: &Path, agent: &str, cwd: &Path, limit: usize) -> Vec<NativeSession> {
    let mut found: Vec<(SystemTime, String, PathBuf)> = files(root, agent, cwd)
        .into_iter()
        .filter_map(|(id, path)| {
            let md = path.symlink_metadata().ok()?;
            let changed = md.modified().ok().filter(|_| md.is_file())?;
            Some((changed, id, path))
        })
        .collect();
    found.sort_by(|a, b| b.cmp(a));
    let running = if agent == "claude" {
        claude_running(root)
    } else {
        Vec::new()
    };
    let now = SystemTime::now();
    found
        .into_iter()
        .filter_map(|(changed, id, path)| {
            let title = title(&path, agent, cwd)?;
            let open = if agent == "claude" {
                running.contains(&id)
            } else {
                // A time in the future is as recent as can be.
                now.duration_since(changed).map_or(true, |d| d < RECENT)
            };
            Some(NativeSession {
                id,
                path,
                title,
                changed,
                open,
            })
        })
        .take(limit)
        .collect()
}

fn files(root: &Path, agent: &str, cwd: &Path) -> Vec<(String, PathBuf)> {
    match agent {
        "claude" => {
            let dir = root.join("projects").join(claude_project_key(cwd));
            json_files(&dir, ".jsonl")
        }
        "codex" => history_files(&root.join("sessions"), agent),
        "pi" | "omp" => history_files(&root.join("agent/sessions"), agent),
        _ => Vec::new(),
    }
    .into_iter()
    .filter_map(|path| {
        let id = if agent == "claude" {
            path.file_stem()?.to_str()?.to_string()
        } else {
            let meta = native_meta(&path, agent, cwd)?;
            // Codex files its helpers' threads like the user's own.
            if !meta["source"]["subagent"].is_null()
                || matches!(
                    meta["thread_source"].as_str(),
                    Some("subagent" | "tui_side_chat")
                )
            {
                return None;
            }
            meta["id"].as_str()?.to_string()
        };
        valid_session_id(&id).then_some((id, path))
    })
    .collect()
}

fn json_files(dir: &Path, end: &str) -> Vec<PathBuf> {
    locate(dir, Last::Follow)
        .and_then(|l| l.dir())
        .and_then(|d| d.entries())
        .unwrap_or_default()
        .into_iter()
        .filter(|e| e.name.to_str().is_some_and(|n| n.ends_with(end)))
        .map(|e| dir.join(e.name))
        .collect()
}

/// The sessions Claude Code has open: each running one has a file named
/// after its process, which a crash leaves behind.
fn claude_running(root: &Path) -> Vec<String> {
    json_files(&root.join("sessions"), ".json")
        .into_iter()
        .filter_map(|path| {
            let v: Value = serde_json::from_slice(&part(&path, 0, TAIL)?).ok()?;
            let pid = i32::try_from(v["pid"].as_i64()?).ok()?;
            alive(pid).then(|| v["sessionId"].as_str().map(str::to_string))?
        })
        .collect()
}

#[cfg(unix)]
fn alive(pid: i32) -> bool {
    use rustix::io::Errno;
    rustix::process::Pid::from_raw(pid).is_some_and(|pid| {
        // Another user's process answers with a refusal.
        !matches!(rustix::process::test_kill_process(pid), Err(Errno::SRCH))
    })
}

/// Not looked up here: a warning too many does no harm.
#[cfg(not(unix))]
fn alive(_pid: i32) -> bool {
    true
}

fn part(path: &Path, from: u64, most: u64) -> Option<Vec<u8>> {
    let mut file: File = locate(path, Last::Keep).ok()?.open(Access::Read).ok()?;
    file.seek(SeekFrom::Start(from)).ok()?;
    let mut buf = Vec::new();
    file.take(most).read_to_end(&mut buf).ok()?;
    Some(buf)
}

fn records(bytes: &[u8]) -> impl DoubleEndedIterator<Item = Value> {
    bytes
        .split(|b| *b == b'\n')
        .filter_map(|line| serde_json::from_slice(line).ok())
}

/// The name the agent gave the conversation, else the first thing the user
/// typed. `None` when nobody typed anything, or it ran in another folder
/// that Claude Code files under the same name.
fn title(path: &Path, agent: &str, cwd: &Path) -> Option<String> {
    let head = part(path, 0, HEAD)?;
    let size = path.symlink_metadata().ok()?.len();
    let first = records(&head).find_map(|rec| {
        if agent == "claude"
            && let Some(at) = rec["cwd"].as_str()
            && claude_project_key(Path::new(at)) == claude_project_key(cwd)
            && Path::new(at) != cwd
        {
            return Some(None);
        }
        typed(&rec, agent).map(Some)
    });
    let first = match first {
        Some(first) => first?,
        // A first message too long to read here, such as a pasted picture.
        None if size > HEAD => String::new(),
        None => return None,
    };
    let named = (agent == "claude")
        .then(|| part(path, size.saturating_sub(TAIL), TAIL))
        .flatten()
        .and_then(|tail| {
            let name = |kind: &str, key: &str| {
                let mut all = records(&tail).rev();
                all.find_map(|r| (r["type"] == kind).then(|| line(r[key].as_str()?))?)
            };
            name("custom-title", "customTitle").or_else(|| name("ai-title", "aiTitle"))
        });
    Some(named.unwrap_or(first))
}

/// What the user typed, if `rec` is that.
fn typed(rec: &Value, agent: &str) -> Option<String> {
    let content = match agent {
        "claude" => {
            let skip = rec["isMeta"] == true || rec["isSidechain"] == true;
            (rec["type"] == "user" && !skip).then_some(&rec["message"]["content"])?
        }
        "codex" => {
            let payload = &rec["payload"];
            if rec["type"] != "event_msg" {
                return None;
            }
            match payload["type"].as_str()? {
                "user_message" => &payload["message"],
                "item_completed" if payload["item"]["type"] == "UserMessage" => {
                    &payload["item"]["content"]
                }
                _ => return None,
            }
        }
        _ => {
            let user = rec["type"] == "message" && rec["message"]["role"] == "user";
            user.then_some(&rec["message"]["content"])?
        }
    };
    let text = match content {
        Value::String(s) => s.as_str(),
        Value::Array(parts) => parts.iter().find_map(|p| p["text"].as_str())?,
        _ => return None,
    };
    // Command output and other context that arrives as a user message.
    line(text).filter(|t| !t.starts_with('<'))
}

/// `text` on one line without control characters, cut to a title's length.
fn line(text: &str) -> Option<String> {
    let text: String = text
        .chars()
        .map(|c| if c.is_control() { ' ' } else { c })
        .collect();
    let text = text.split_whitespace().collect::<Vec<_>>().join(" ");
    if text.chars().count() > TITLE_CHARS {
        return Some(text.chars().take(TITLE_CHARS - 1).chain(['…']).collect());
    }
    (!text.is_empty()).then_some(text)
}
