//! Codex rollouts, read from the finished items they record.

use serde_json::Value;
use serde_json::json;

use super::Event;
use super::Transcript;
use super::added_context;
use super::short_path;
use super::text;
use super::text_content;
use super::timestamp;

pub fn is_line(line: &Value) -> bool {
    line["type"] == "session_meta" && line["payload"].is_object()
}

pub fn read(lines: &[Value]) -> anyhow::Result<Transcript> {
    let mut transcript = Transcript {
        agent: "Codex",
        cwd: lines
            .iter()
            .find(|line| is_line(line))
            .and_then(|line| line["payload"]["cwd"].as_str())
            .map(str::to_string),
        ..Transcript::default()
    };
    let mut ms = 0;
    let mut items = 0;
    // The turn of the last prompt; more input to it is no new prompt.
    let mut turn = None;
    for line in lines {
        ms = timestamp(line).unwrap_or(ms);
        let payload = &line["payload"];
        match (text(line, "type"), text(payload, "type")) {
            ("event_msg", "turn_aborted") => transcript.push(ms, Event::Cancelled),
            ("event_msg", "item_completed") => {
                items += 1;
                let end = payload["completed_at_ms"].as_i64().unwrap_or(ms);
                let start = payload["started_at_ms"].as_i64().unwrap_or(end).min(end);
                let item = &payload["item"];
                if item["type"] == "UserMessage" {
                    let current = payload["turn_id"].as_str();
                    if turn.is_none() || turn != current {
                        transcript.push(start, Event::Prompt(user_text(item)));
                    }
                    turn = current.or(turn);
                } else {
                    add_item(&mut transcript, item, items, start, end);
                }
            }
            ("response_item", "function_call") if payload["name"] == "update_plan" => {
                if let Some(plan) = plan(text(payload, "arguments")) {
                    transcript.push(ms, Event::Update(plan));
                }
            }
            _ => {}
        }
    }
    anyhow::ensure!(
        items > 0,
        "this Codex transcript records no finished items; it is empty or from an older version"
    );
    Ok(transcript)
}

fn joined(parts: &Value, key: Option<&str>) -> String {
    parts
        .as_array()
        .into_iter()
        .flatten()
        .filter_map(|part| key.map_or(part, |key| &part[key]).as_str())
        .collect::<Vec<_>>()
        .join("\n\n")
}

fn user_text(item: &Value) -> String {
    let parts = item["content"].as_array().into_iter().flatten();
    let parts: Vec<&str> = parts
        .filter_map(|part| part["text"].as_str())
        .filter(|text| !added_context(text))
        .collect();
    parts.join("\n\n")
}

fn plan(arguments: &str) -> Option<Value> {
    let arguments: Value = serde_json::from_str(arguments).ok()?;
    let entries: Vec<Value> = arguments["plan"]
        .as_array()?
        .iter()
        .map(|step| {
            let status = match text(step, "status") {
                known @ ("in_progress" | "completed") => known,
                _ => "pending",
            };
            json!({ "content": text(step, "step"), "priority": "medium", "status": status })
        })
        .collect();
    Some(json!({ "sessionUpdate": "plan", "entries": entries }))
}

struct Call {
    title: String,
    kind: &'static str,
    input: Value,
    locations: Vec<Value>,
    content: Vec<Value>,
    output: Value,
}

impl Call {
    fn new(title: impl Into<String>, kind: &'static str) -> Self {
        Self {
            title: title.into(),
            kind,
            input: Value::Null,
            locations: Vec::new(),
            content: Vec::new(),
            output: Value::Null,
        }
    }
}

fn add_item(transcript: &mut Transcript, item: &Value, number: usize, start: i64, end: i64) {
    let cwd = transcript.cwd.as_deref();
    let call = match text(item, "type") {
        kind @ ("AgentMessage" | "Plan" | "Reasoning") => {
            let said = match kind {
                "AgentMessage" => joined(&item["content"], Some("text")),
                "Plan" => text(item, "text").to_string(),
                _ => joined(&item["summary_text"], None),
            };
            if !said.trim().is_empty() {
                let event = if kind == "Reasoning" {
                    Event::Thought(said)
                } else {
                    Event::Text(said)
                };
                transcript.push(end, event);
            }
            return;
        }
        "CommandExecution" => command(item, cwd),
        "FileChange" => file_change(item, cwd),
        "WebSearch" => Call {
            input: json!({ "query": item["query"] }),
            ..Call::new(format!("Web search: {}", text(item, "query")), "fetch")
        },
        "McpToolCall" => {
            let title = format!("{}/{}", text(item, "server"), text(item, "tool"));
            let shown = joined(&item["result"]["content"], Some("text"));
            Call {
                input: item["arguments"].clone(),
                content: (!shown.is_empty())
                    .then(|| text_content(&shown))
                    .into_iter()
                    .collect(),
                ..Call::new(title, "other")
            }
        }
        "ImageView" => {
            let path = text(item, "path");
            Call {
                locations: vec![json!({ "path": path })],
                ..Call::new(format!("View image {}", short_path(path, cwd)), "read")
            }
        }
        "SubAgentActivity" => {
            let title = format!(
                "Subagent {}: {}",
                text(item, "agent_path"),
                text(item, "kind")
            );
            Call::new(title, "think")
        }
        "ContextCompaction" => Call::new("Compress context", "other"),
        _ => return,
    };
    let failed =
        matches!(text(item, "status"), "failed" | "declined") || item["result"]["isError"] == true;
    let id = match text(item, "id") {
        "" => format!("item-{number}"),
        id => id.to_string(),
    };
    let mut begin = json!({
        "sessionUpdate": "tool_call",
        "toolCallId": id,
        "title": call.title,
        "kind": call.kind,
        "status": "in_progress",
    });
    let mut done = json!({
        "sessionUpdate": "tool_call_update",
        "toolCallId": id,
        "status": if failed { "failed" } else { "completed" },
    });
    if !call.input.is_null() {
        begin["rawInput"] = call.input;
    }
    if !call.locations.is_empty() {
        begin["locations"] = call.locations.into();
    }
    if !call.content.is_empty() {
        // An edit shows what it is about to do.
        let target = if call.kind == "edit" {
            &mut begin
        } else {
            &mut done
        };
        target["content"] = call.content.into();
    }
    if !call.output.is_null() {
        done["rawOutput"] = call.output;
    }
    transcript.push(start, Event::Update(begin));
    transcript.push(end, Event::Update(done));
}

fn command(item: &Value, cwd: Option<&str>) -> Call {
    let words: Vec<&str> = item["command"]
        .as_array()
        .into_iter()
        .flatten()
        .filter_map(Value::as_str)
        .collect();
    // `bash -lc "<script>"`: the script is what the model wrote.
    let script = match words.as_slice() {
        [_, flag, script] if flag.starts_with('-') => (*script).to_string(),
        words => words.join(" "),
    };
    let parsed = item["parsed_cmd"].as_array().map_or(&[][..], Vec::as_slice);
    let only = |kinds: &[&str]| {
        !parsed.is_empty()
            && parsed
                .iter()
                .all(|part| kinds.contains(&text(part, "type")))
    };
    let mut call = if only(&["read"]) {
        let names: Vec<&str> = parsed.iter().map(|part| text(part, "name")).collect();
        let mut call = Call::new(format!("Read {}", names.join(", ")), "read");
        let folder = item["cwd"].as_str().or(cwd).unwrap_or("");
        call.locations = parsed
            .iter()
            .map(|part| {
                let path = std::path::Path::new(folder).join(text(part, "path"));
                json!({ "path": path.display().to_string() })
            })
            .collect();
        call
    } else if only(&["search", "list_files"]) {
        let titles: Vec<String> = parsed.iter().map(search_title).collect();
        Call::new(titles.join(", "), "search")
    } else {
        Call::new(script.clone(), "execute")
    };
    call.input = json!({ "command": script });
    let output = text(item, "aggregated_output");
    if !output.is_empty() {
        call.content.push(text_content(output));
    }
    call.output = json!({ "exit_code": item["exit_code"] });
    call
}

fn search_title(part: &Value) -> String {
    let (query, path) = (text(part, "query"), text(part, "path"));
    match (query, path) {
        ("", "") => "List files".to_string(),
        ("", path) => format!("List {path}"),
        (query, "") => format!("Search {query}"),
        (query, path) => format!("Search {query} in {path}"),
    }
}

fn file_change(item: &Value, cwd: Option<&str>) -> Call {
    let mut call = Call::new("", "edit");
    let mut names = Vec::new();
    for (path, change) in item["changes"].as_object().into_iter().flatten() {
        names.push(short_path(path, cwd));
        call.locations.push(json!({ "path": path }));
        let diff = |old: Value, new: &str| json!({ "type": "diff", "path": path, "oldText": old, "newText": new });
        match text(change, "type") {
            "add" => call
                .content
                .push(diff(Value::Null, text(change, "content"))),
            "delete" => call.content.push(diff(change["content"].clone(), "")),
            _ => {
                for (old, new) in hunks(text(change, "unified_diff")) {
                    call.content.push(diff(old.into(), &new));
                }
            }
        }
    }
    call.title = format!("Edit {}", names.join(", "));
    call
}

/// The old and new text of each hunk of a unified diff.
fn hunks(diff: &str) -> Vec<(String, String)> {
    let mut hunks: Vec<(String, String)> = Vec::new();
    for line in diff.split_inclusive('\n') {
        if line.starts_with("@@") {
            hunks.push(Default::default());
            continue;
        }
        // Lines before the first hunk are the file header.
        let Some((old, new)) = hunks.last_mut() else {
            continue;
        };
        match line.split_at_checked(1) {
            Some(("-", rest)) => old.push_str(rest),
            Some(("+", rest)) => new.push_str(rest),
            Some((" ", rest)) => {
                old.push_str(rest);
                new.push_str(rest);
            }
            _ => {}
        }
    }
    hunks
}

#[cfg(test)]
mod tests {
    use super::*;
    use pretty_assertions::assert_eq;

    #[test]
    fn hunks_give_both_sides() {
        let diff = "--- a\n+++ b\n@@ -1,2 +1,2 @@\n one\n-two\n+2\n@@ -9 +9 @@\n--- x\n";
        assert_eq!(
            hunks(diff),
            vec![
                ("one\ntwo\n".to_string(), "one\n2\n".to_string()),
                ("-- x\n".to_string(), String::new()),
            ]
        );
    }

    #[test]
    fn commands_keep_only_the_script() {
        let item = json!({
            "command": ["/bin/bash", "-lc", "make"], "aggregated_output": "", "exit_code": 2,
            "parsed_cmd": [{ "type": "unknown", "cmd": "make" }],
        });
        let call = command(&item, None);
        assert_eq!((call.title.as_str(), call.kind), ("make", "execute"));
        assert_eq!(call.output, json!({ "exit_code": 2 }));
        assert!(call.content.is_empty());
    }
}
