//! Transcripts of pi and omp, which share a format: a tree of entries, of
//! which the last one and those above it are the conversation.

use std::collections::{HashMap, HashSet};

use serde_json::{Value, json};

use super::{Event, Transcript, added_context, short_path, text, text_content, timestamp};

pub fn is_line(line: &Value) -> bool {
    line["type"] == "session" && line["cwd"].is_string()
}

pub fn read(lines: &[Value]) -> Transcript {
    let mut transcript = Transcript {
        agent: "pi",
        cwd: lines
            .iter()
            .find(|line| is_line(line))
            .and_then(|line| line["cwd"].as_str())
            .map(str::to_string),
        ..Transcript::default()
    };
    let kept = branch(lines);
    let mut ms = 0;
    for line in lines.iter().filter(|line| line["type"] == "message") {
        if !line["id"].as_str().is_none_or(|id| kept.contains(id)) {
            continue;
        }
        // The order of the lines holds even if a clock went back.
        ms = ms.max(timestamp(line).unwrap_or(ms));
        let message = &line["message"];
        match text(message, "role") {
            "user" => {
                let said = said(&message["content"]);
                if !said.trim().is_empty() {
                    transcript.push(ms, Event::Prompt(said));
                }
            }
            "assistant" => assistant(&mut transcript, ms, &message["content"]),
            "toolResult" => {
                let shown = said(&message["content"]);
                let mut update = json!({
                    "sessionUpdate": "tool_call_update",
                    "toolCallId": message["toolCallId"],
                    "status": if message["isError"] == true { "failed" } else { "completed" },
                });
                if !shown.is_empty() {
                    update["content"] = json!([text_content(&shown)]);
                }
                transcript.push(ms, Event::Update(update));
            }
            _ => {}
        }
    }
    transcript
}

/// The ids from the last entry up to the first.
fn branch(lines: &[Value]) -> HashSet<&str> {
    let parents: HashMap<&str, Option<&str>> = lines
        .iter()
        .filter(|line| line["type"] != "session")
        .filter_map(|line| Some((line["id"].as_str()?, line["parentId"].as_str())))
        .collect();
    let mut at = lines
        .iter()
        .rev()
        .filter(|line| line["type"] != "session")
        .find_map(|line| line["id"].as_str());
    let mut kept = HashSet::new();
    while let Some(id) = at {
        // A loop would be a broken file.
        if !kept.insert(id) {
            break;
        }
        at = parents.get(id).copied().flatten();
    }
    kept
}

fn said(content: &Value) -> String {
    if let Some(text) = content.as_str() {
        return text.to_string();
    }
    let parts = content.as_array().into_iter().flatten();
    let parts: Vec<&str> = parts
        .filter_map(|part| match text(part, "type") {
            "text" => Some(text(part, "text")).filter(|text| !added_context(text)),
            "image" => Some("[image]"),
            _ => None,
        })
        .collect();
    parts.join("\n")
}

fn assistant(transcript: &mut Transcript, ms: i64, content: &Value) {
    if let Some(text) = content.as_str() {
        transcript.push(ms, Event::Text(text.to_string()));
    }
    for part in content.as_array().into_iter().flatten() {
        let event = match text(part, "type") {
            "text" => Event::Text(text(part, "text").to_string()),
            "thinking" => Event::Thought(text(part, "thinking").to_string()),
            "toolCall" => Event::Update(call(part, transcript.cwd.as_deref())),
            _ => continue,
        };
        if matches!(&event, Event::Text(said) | Event::Thought(said) if said.trim().is_empty()) {
            continue;
        }
        transcript.push(ms, event);
    }
}

fn call(part: &Value, cwd: Option<&str>) -> Value {
    let (name, input) = (text(part, "name"), &part["arguments"]);
    let kind = match name {
        "bash" => "execute",
        "read" => "read",
        "edit" | "write" => "edit",
        "grep" | "find" | "ls" => "search",
        _ => "other",
    };
    let about = ["command", "path", "pattern", "query", "url"]
        .into_iter()
        .map(|key| text(input, key))
        .find(|value| !value.is_empty())
        .unwrap_or("");
    let title = match kind {
        "execute" if !about.is_empty() => about.to_string(),
        _ => format!("{name} {}", short_path(about, cwd)),
    };
    json!({
        "sessionUpdate": "tool_call",
        "toolCallId": part["id"],
        "title": title.trim(),
        "kind": kind,
        "status": "pending",
        "rawInput": input,
    })
}
