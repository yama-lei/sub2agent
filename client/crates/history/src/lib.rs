//! The agents' own transcripts as ACP messages, and ACP messages as text
//! that another agent can read (spec §13.19). Transcripts are only read.

mod claude;
mod codex;
mod pi;
mod text;

use std::collections::BTreeSet;
use std::fs::File;
use std::io::{BufRead, BufReader};
use std::path::{Path, PathBuf};

use serde_json::{Value, json};

pub use text::{Dialogue, holds_secret, one_line};

/// Longest string kept when only the dialogue is wanted: tool output and
/// pictures are most of a transcript.
const LONG_STRING: usize = 64 << 10;

/// What a transcript says.
#[derive(Default)]
pub struct Transcript {
    pub agent: &'static str,
    pub cwd: Option<String>,
    pub events: Vec<Timed>,
    /// Ids of the Claude Code tool calls so far, subagents included.
    calls: BTreeSet<String>,
    /// Every file that was read; none of them may be written to.
    pub sources: Vec<PathBuf>,
    pub subagents: usize,
    /// Lines that are not JSON, such as one still being written.
    pub unreadable: usize,
}

pub struct Timed {
    pub ms: i64,
    pub event: Event,
}

pub enum Event {
    /// The user's prompt, which starts a turn.
    Prompt(String),
    /// The user stopped the turn.
    Cancelled,
    Text(String),
    Thought(String),
    /// A raw ACP `session/update`.
    Update(Value),
}

impl Transcript {
    fn push(&mut self, ms: i64, event: Event) {
        self.events.push(Timed { ms, event });
    }

    /// The events in the order they happened.
    pub fn ordered(&self) -> Vec<&Timed> {
        let mut order: Vec<&Timed> = self.events.iter().collect();
        order.sort_by_key(|timed| timed.ms);
        order
    }
}

/// Reads a transcript of Claude Code, with its subagents, Codex, pi or omp.
pub fn read(path: &Path) -> anyhow::Result<Transcript> {
    let (lines, unreadable) = json_lines(path, false)?;
    let mut transcript = parse(&lines)?;
    if transcript.agent == claude::NAME {
        claude::read_subagents(path, &mut transcript)?;
    }
    transcript.sources.push(path.to_path_buf());
    transcript.unreadable += unreadable;
    Ok(transcript)
}

/// What the user and the agent said to each other in a transcript, with the
/// titles of the tool calls, as ACP `session/update`s.
pub fn dialogue(path: &Path) -> anyhow::Result<Vec<Value>> {
    let (lines, _) = json_lines(path, true)?;
    let transcript = parse(&lines)?;
    drop(lines);
    let mut updates = Vec::new();
    for (number, timed) in transcript.ordered().into_iter().enumerate() {
        let (kind, text) = match &timed.event {
            Event::Prompt(text) => ("user_message_chunk", text),
            Event::Text(text) => ("agent_message_chunk", text),
            Event::Update(update) => {
                updates.push(update.clone());
                continue;
            }
            Event::Cancelled | Event::Thought(_) => continue,
        };
        updates.push(json!({
            "sessionUpdate": kind,
            "messageId": number.to_string(),
            "content": { "type": "text", "text": text },
        }));
    }
    Ok(updates)
}

fn parse(lines: &[Value]) -> anyhow::Result<Transcript> {
    if lines.iter().any(codex::is_line) {
        codex::read(lines)
    } else if lines.iter().any(claude::is_line) {
        Ok(claude::read(lines))
    } else if lines.iter().any(pi::is_line) {
        Ok(pi::read(lines))
    } else {
        anyhow::bail!("this is not a transcript of Claude Code, Codex, pi or omp");
    }
}

/// The JSON values of a file, and how many lines were none. With `cut`,
/// long strings end early.
fn json_lines(path: &Path, cut: bool) -> anyhow::Result<(Vec<Value>, usize)> {
    let mut values = Vec::new();
    let mut unreadable = 0;
    for line in BufReader::new(File::open(path)?).split(b'\n') {
        let line = line?;
        if line.trim_ascii().is_empty() {
            continue;
        }
        match serde_json::from_slice(&line) {
            Ok(mut value) => {
                if cut && line.len() > LONG_STRING {
                    shorten(&mut value);
                }
                values.push(value);
            }
            Err(_) => unreadable += 1,
        }
    }
    Ok((values, unreadable))
}

fn shorten(value: &mut Value) {
    match value {
        Value::String(text) if text.len() > LONG_STRING => {
            text.truncate(text.floor_char_boundary(LONG_STRING));
            text.push('…');
            text.shrink_to_fit();
        }
        Value::Array(items) => items.iter_mut().for_each(shorten),
        Value::Object(map) => map.values_mut().for_each(shorten),
        _ => {}
    }
}

/// A string field, or nothing.
fn text<'a>(value: &'a Value, key: &str) -> &'a str {
    value[key].as_str().unwrap_or("")
}

/// The line's `timestamp` in milliseconds.
fn timestamp(line: &Value) -> Option<i64> {
    let at = chrono::DateTime::parse_from_rfc3339(line["timestamp"].as_str()?).ok()?;
    Some(at.timestamp_millis())
}

/// A tool call's `content` entry.
fn text_content(text: &str) -> Value {
    json!({ "type": "content", "content": { "type": "text", "text": text } })
}

/// `path` as seen from `cwd`, for titles.
fn short_path<'a>(path: &'a str, cwd: Option<&str>) -> &'a str {
    cwd.and_then(|cwd| path.strip_prefix(cwd))
        .and_then(|rest| rest.strip_prefix(['/', '\\']))
        .unwrap_or(path)
}

/// Context that sub wrote for the agent, not words of the user.
fn added_context(text: &str) -> bool {
    text.starts_with(sub_wire::acp::HANDOFF_INTRO)
        || text.starts_with(sub_wire::acp::INTERRUPTED_INTRO)
}

#[cfg(test)]
mod tests {
    use super::*;
    use pretty_assertions::assert_eq;

    #[test]
    fn titles_use_paths_below_the_folder() {
        assert_eq!(short_path("/w/app/src/a.rs", Some("/w/app")), "src/a.rs");
        assert_eq!(
            short_path("/w/app-old/a.rs", Some("/w/app")),
            "/w/app-old/a.rs"
        );
        assert_eq!(short_path("/etc/hosts", None), "/etc/hosts");
    }
}
