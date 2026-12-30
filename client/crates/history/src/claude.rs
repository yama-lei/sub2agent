//! Claude Code transcripts, as the Claude ACP adapter would report them.

use std::collections::BTreeMap;
use std::collections::BTreeSet;
use std::path::Path;

use anyhow::Context;
use serde_json::Value;
use serde_json::json;

use super::Event;
use super::Transcript;
use super::added_context;
use super::json_lines;
use super::short_path;
use super::text;
use super::text_content;
use super::timestamp;

pub fn is_line(line: &Value) -> bool {
    matches!(text(line, "type"), "user" | "assistant") && line["message"].is_object()
}

pub const NAME: &str = "Claude Code";

/// The conversation without its subagents.
pub fn read(lines: &[Value]) -> Transcript {
    let mut transcript = Transcript {
        agent: NAME,
        cwd: lines
            .iter()
            .find_map(|line| line["cwd"].as_str())
            .map(str::to_string),
        ..Transcript::default()
    };
    Reader::new(&mut transcript, None).lines(lines);
    transcript
}

/// Reads `<session>/subagents/*.jsonl`; the `.meta.json` next to each one
/// names the tool call that started it.
pub fn read_subagents(path: &Path, transcript: &mut Transcript) -> anyhow::Result<()> {
    let dir = path.with_extension("").join("subagents");
    let entries = match std::fs::read_dir(&dir) {
        Ok(entries) => entries,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Ok(()),
        Err(err) => return Err(err).with_context(|| format!("reading {}", dir.display())),
    };
    let mut files = Vec::new();
    for entry in entries {
        let file = entry?.path();
        if file
            .extension()
            .is_some_and(|extension| extension == "jsonl")
        {
            files.push(file);
        }
    }
    files.sort();
    for file in files {
        let meta = std::fs::read(file.with_extension("meta.json"))
            .ok()
            .and_then(|bytes| serde_json::from_slice::<Value>(&bytes).ok())
            .unwrap_or_default();
        // Without its call there is nothing to show it under.
        let Some(parent) = meta["toolUseId"].as_str() else {
            continue;
        };
        let (lines, unreadable) =
            json_lines(&file, false).with_context(|| format!("reading {}", file.display()))?;
        Reader::new(transcript, Some(parent)).lines(&lines);
        transcript.unreadable += unreadable;
        transcript.subagents += 1;
        transcript.sources.push(file);
    }
    Ok(())
}

struct Reader<'a> {
    transcript: &'a mut Transcript,
    /// The call that started this subagent.
    parent: Option<&'a str>,
    /// Name and input of the calls so far.
    calls: BTreeMap<String, (String, Value)>,
    seen: BTreeSet<String>,
    ms: i64,
}

impl<'a> Reader<'a> {
    fn new(transcript: &'a mut Transcript, parent: Option<&'a str>) -> Self {
        Self {
            transcript,
            parent,
            calls: BTreeMap::new(),
            seen: BTreeSet::new(),
            ms: 0,
        }
    }

    fn lines(&mut self, lines: &[Value]) {
        for line in lines.iter().filter(|line| is_line(line)) {
            let sidechain = line["isSidechain"] == true;
            if sidechain != self.parent.is_some()
                || line["isMeta"] == true
                || line["isCompactSummary"] == true
            {
                continue;
            }
            // A resumed session can repeat lines.
            if let Some(uuid) = line["uuid"].as_str()
                && !self.seen.insert(uuid.to_string())
            {
                continue;
            }
            // The order of the lines holds even if a clock went back.
            self.ms = self.ms.max(timestamp(line).unwrap_or(self.ms));
            if line["type"] == "assistant" {
                self.assistant(&line["message"]["content"]);
            } else {
                self.user(line);
            }
        }
    }

    fn push(&mut self, event: Event) {
        self.transcript.push(self.ms, event);
    }

    fn assistant(&mut self, content: &Value) {
        if let Some(text) = content.as_str() {
            self.say("agent_message_chunk", text);
        }
        for block in content.as_array().into_iter().flatten() {
            match text(block, "type") {
                "text" => self.say("agent_message_chunk", text(block, "text")),
                "thinking" => self.say("agent_thought_chunk", text(block, "thinking")),
                "tool_use" => self.call(block),
                _ => {}
            }
        }
    }

    fn say(&mut self, kind: &str, text: &str) {
        if text.trim().is_empty() {
            return;
        }
        let event = if self.parent.is_some() {
            Event::Update(json!({
                "sessionUpdate": kind,
                "content": { "type": "text", "text": text },
                "_meta": self.meta(None),
            }))
        } else if kind == "agent_thought_chunk" {
            Event::Thought(text.to_string())
        } else {
            Event::Text(text.to_string())
        };
        self.push(event);
    }

    fn meta(&self, tool: Option<&str>) -> Value {
        let mut claude = json!({});
        if let Some(tool) = tool {
            claude["toolName"] = tool.into();
        }
        if let Some(parent) = self.parent {
            claude["parentToolUseId"] = parent.into();
        }
        json!({ "claudeCode": claude })
    }

    fn call(&mut self, block: &Value) {
        let (id, name, input) = (text(block, "id"), text(block, "name"), &block["input"]);
        if id.is_empty() {
            return;
        }
        // A fork starts with a copy of the calls made before it.
        if !self.transcript.calls.insert(id.to_string()) {
            return;
        }
        self.calls
            .insert(id.to_string(), (name.to_string(), input.clone()));
        if name == "TodoWrite" {
            if self.parent.is_none() {
                self.push(Event::Update(plan(input)));
            }
            return;
        }
        let shape = shape(name, input, self.transcript.cwd.as_deref());
        let mut update = json!({
            "sessionUpdate": "tool_call",
            "toolCallId": id,
            "title": shape.title,
            "kind": shape.kind,
            "status": "pending",
            "rawInput": input,
            "_meta": self.meta(Some(name)),
        });
        if !shape.content.is_empty() {
            update["content"] = shape.content.into();
        }
        if let Some(location) = shape.location {
            update["locations"] = json!([location]);
        }
        self.push(Event::Update(update));
    }

    fn user(&mut self, line: &Value) {
        let content = &line["message"]["content"];
        let blocks = content.as_array().map_or(&[][..], Vec::as_slice);
        let mut prompt = content.as_str().unwrap_or("").to_string();
        let mut answers = false;
        for block in blocks {
            match text(block, "type") {
                "tool_result" => {
                    answers = true;
                    self.result(block, &line["toolUseResult"]);
                }
                "text" if added_context(text(block, "text")) => {}
                "text" => add_line(&mut prompt, text(block, "text")),
                "image" => add_line(&mut prompt, "[image]"),
                _ => {}
            }
        }
        if self.parent.is_some() {
            return;
        }
        if prompt.starts_with("[Request interrupted by user") {
            self.push(Event::Cancelled);
        } else if !answers && is_human(line) && !prompt.trim().is_empty() {
            // Output of a local command, not something the model was asked.
            if !prompt.starts_with("<local-command-") {
                self.push(Event::Prompt(prompt));
            }
        }
    }

    fn result(&mut self, block: &Value, structured: &Value) {
        let id = text(block, "tool_use_id");
        let Some((name, input)) = self.calls.get(id).cloned() else {
            return;
        };
        if name == "TodoWrite" {
            return;
        }
        let failed = block["is_error"] == true;
        let raw = without_images(&block["content"]);
        let mut update = json!({
            "sessionUpdate": "tool_call_update",
            "toolCallId": id,
            "status": if failed { "failed" } else { "completed" },
            "rawOutput": raw,
            "_meta": self.meta(Some(&name)),
        });
        if let Some(content) = result_content(&name, &input, &raw, structured, failed) {
            update["content"] = content;
        }
        self.push(Event::Update(update));
    }
}

/// Background tasks and other agents also write `user` lines.
fn is_human(line: &Value) -> bool {
    matches!(line["origin"]["kind"].as_str(), None | Some("human"))
        && line["promptSource"] != "system"
}

fn add_line(text: &mut String, line: &str) {
    if !text.is_empty() {
        text.push('\n');
    }
    text.push_str(line);
}

fn plan(input: &Value) -> Value {
    let entries: Vec<Value> = input["todos"]
        .as_array()
        .into_iter()
        .flatten()
        .map(|todo| {
            let status = match text(todo, "status") {
                known @ ("in_progress" | "completed") => known,
                _ => "pending",
            };
            json!({ "content": text(todo, "content"), "priority": "medium", "status": status })
        })
        .collect();
    json!({ "sessionUpdate": "plan", "entries": entries })
}

struct Shape {
    title: String,
    kind: &'static str,
    content: Vec<Value>,
    location: Option<Value>,
}

/// How a call is announced.
fn shape(name: &str, input: &Value, cwd: Option<&str>) -> Shape {
    let given = |key: &str| text(input, key);
    let or = |text: &str, fallback: &str| if text.is_empty() { fallback } else { text }.to_string();
    let path = given("file_path");
    let file = short_path(path, cwd);
    let at = |line: Option<u64>| match line {
        _ if path.is_empty() => None,
        Some(line) => Some(json!({ "path": path, "line": line })),
        None => Some(json!({ "path": path })),
    };
    let diff = |old: Value, new: &str| {
        vec![json!({ "type": "diff", "path": path, "oldText": old, "newText": new })]
    };
    let (title, kind, content, location) = match name {
        "Bash" | "PowerShell" => (or(given("command"), "Terminal"), "execute", vec![], None),
        "Read" => {
            let from = input["offset"].as_u64();
            let lines = match (from, input["limit"].as_u64()) {
                (None | Some(0), None) => String::new(),
                (from, None) => format!(" (from line {})", from.unwrap_or(1)),
                (from, Some(limit)) => {
                    let from = from.unwrap_or(1).max(1);
                    let to = from.saturating_add(limit).saturating_sub(1);
                    format!(" ({from} - {to})")
                }
            };
            (
                format!("Read {file}{lines}"),
                "read",
                vec![],
                at(from.or(Some(1))),
            )
        }
        "Edit" => (
            format!("Edit {file}"),
            "edit",
            diff(given("old_string").into(), given("new_string")),
            at(None),
        ),
        "Write" => (
            format!("Write {file}"),
            "edit",
            diff(Value::Null, given("content")),
            at(None),
        ),
        "Glob" | "Grep" => {
            let tool = if name == "Glob" { "Find" } else { "grep" };
            let mut title = format!("{tool} \"{}\"", given("pattern"));
            let folder = given("path");
            if !folder.is_empty() {
                title.push(' ');
                title.push_str(short_path(folder, cwd));
            }
            let location = (!folder.is_empty()).then(|| json!({ "path": folder }));
            (title, "search", vec![], location)
        }
        "WebSearch" => (
            format!("Search \"{}\"", given("query")),
            "fetch",
            vec![],
            None,
        ),
        "WebFetch" => (format!("Fetch {}", given("url")), "fetch", vec![], None),
        "Agent" | "Task" => {
            let prompt = given("prompt");
            let content = (!prompt.is_empty()).then(|| text_content(prompt));
            let title = or(given("description"), "Task");
            (title, "think", content.into_iter().collect(), None)
        }
        "Skill" => (
            format!("Load skill: {}", given("skill")),
            "other",
            vec![],
            None,
        ),
        "EnterPlanMode" => (name.to_string(), "switch_mode", vec![], None),
        "ExitPlanMode" => {
            let plan = vec![text_content(given("plan"))];
            ("Approve Plan".to_string(), "switch_mode", plan, None)
        }
        "TaskCreate" | "TaskUpdate" | "TaskList" | "TaskGet" => {
            (name.to_string(), "think", vec![], None)
        }
        _ => {
            let title = name
                .strip_prefix("mcp__")
                .and_then(|rest| rest.split_once("__"))
                .map_or_else(
                    || or(name, "Unknown tool"),
                    |(server, tool)| format!("{server}: {tool}"),
                );
            (title, "other", vec![], None)
        }
    };
    Shape {
        title,
        kind,
        content,
        location,
    }
}

/// What a result puts in the place of the call's content, if anything.
fn result_content(
    name: &str,
    input: &Value,
    raw: &Value,
    structured: &Value,
    failed: bool,
) -> Option<Value> {
    let output = result_text(raw);
    if failed {
        return (!output.is_empty()).then(|| json!([text_content(&fence(&output, ""))]));
    }
    let shown = match name {
        // The announced diff stays, unless the old text is known only now.
        "Edit" => return None,
        "Write" => {
            let old = structured["originalFile"].as_str()?;
            return Some(json!([{
                "type": "diff",
                "path": text(input, "file_path"),
                "oldText": old,
                "newText": text(input, "content"),
            }]));
        }
        "Bash" | "PowerShell" if !output.trim().is_empty() => fence(output.trim_end(), "console"),
        "Read" if !output.is_empty() => fence(&without_reminders(&output), ""),
        "WebSearch" => match search_hits(structured) {
            hits if hits.is_empty() => output,
            hits => hits,
        },
        _ => output,
    };
    (!shown.trim().is_empty()).then(|| json!([text_content(&shown)]))
}

/// `title (url)`, one line per hit.
fn search_hits(structured: &Value) -> String {
    structured["results"]
        .as_array()
        .into_iter()
        .flatten()
        .flat_map(|result| result["content"].as_array().into_iter().flatten())
        .map(|hit| format!("{} ({})", text(hit, "title"), text(hit, "url")))
        .collect::<Vec<_>>()
        .join("\n")
}

fn result_text(content: &Value) -> String {
    if let Some(text) = content.as_str() {
        return text.to_string();
    }
    let mut out = String::new();
    for block in content.as_array().into_iter().flatten() {
        if block["type"] == "text" {
            add_line(&mut out, text(block, "text"));
        }
    }
    out
}

/// Pictures would make up most of the file; a word stands in for each.
fn without_images(content: &Value) -> Value {
    match content {
        Value::Array(blocks) => blocks
            .iter()
            .map(|block| {
                if matches!(text(block, "type"), "image" | "document") {
                    json!({ "type": "text", "text": format!("[{}]", text(block, "type")) })
                } else {
                    block.clone()
                }
            })
            .collect(),
        other => other.clone(),
    }
}

/// Notes to the model that the adapter does not show.
fn without_reminders(text: &str) -> String {
    const START: &str = "<system-reminder>";
    const END: &str = "</system-reminder>";
    let mut out = String::with_capacity(text.len());
    let mut rest = text;
    while let Some(start) = rest.find(START) {
        let Some(end) = rest[start..].find(END) else {
            break;
        };
        out.push_str(&rest[..start]);
        rest = &rest[start + end + END.len()..];
    }
    out.push_str(rest);
    out
}

/// A Markdown code block that no line of `text` can close.
fn fence(text: &str, language: &str) -> String {
    let mut marks = "```".to_string();
    while text.contains(&marks) {
        marks.push('`');
    }
    let end = if text.ends_with('\n') { "" } else { "\n" };
    format!("{marks}{language}\n{text}{end}{marks}")
}

#[cfg(test)]
mod tests {
    use super::*;
    use pretty_assertions::assert_eq;

    #[test]
    fn fences_are_longer_than_any_inside() {
        assert_eq!(fence("a", "console"), "```console\na\n```");
        assert_eq!(fence("```\nb\n```\n", ""), "````\n```\nb\n```\n````");
    }

    #[test]
    fn reminders_are_cut_out() {
        let text = "a<system-reminder>x</system-reminder>b<system-reminder>";
        assert_eq!(without_reminders(text), "ab<system-reminder>");
    }

    #[test]
    fn mcp_tools_show_their_server() {
        let title = |name| shape(name, &Value::Null, None).title;
        assert_eq!(title("mcp__notes__add_note"), "notes: add_note");
        assert_eq!(title("Other"), "Other");
    }
}
