//! How codex's thread items look as ACP tool calls. The Go bridge
//! (internal/acp/codex_items.go) does the same; both are held to
//! internal/acp/testdata/codex_items.json.

use std::collections::HashMap;

use serde_json::{Map, Value, json};

use super::{text, tool_kind};

/// An update for the editor, and its session.
pub(super) type Update = (String, Value);

/// The agents that codex started, by thread. Codex runs each in a thread of
/// its own; the editor sees them inside the call that started them.
#[derive(Default)]
pub(super) struct Agents {
    threads: HashMap<String, Agent>,
    /// What the file changes that are not over yet are called, by item. The
    /// request to approve one does not say what it changes.
    changes: HashMap<String, String>,
}

struct Agent {
    session: String,
    /// The call that started it.
    call: String,
    /// The outermost of those: agents do not nest any further on screen.
    parent: String,
    /// Its last message, which is its result if nothing follows.
    said: Option<(String, String)>,
    done: bool,
}

impl Agent {
    fn say(&mut self) -> Option<Update> {
        let (id, said) = self.said.take()?;
        let update = json!({
            "sessionUpdate": "agent_message_chunk", "messageId": id,
            "content": { "type": "text", "text": said },
            "_meta": about(&[("parent", json!(self.parent))]),
        });
        Some((self.session.clone(), update))
    }

    fn end(&mut self, failed: bool, message: &str) -> Option<Update> {
        if std::mem::replace(&mut self.done, true) {
            return None;
        }
        let result = self
            .said
            .take()
            .map_or(message.to_string(), |(_, said)| said);
        let status = if failed { "failed" } else { "completed" };
        let mut update = json!({ "sessionUpdate": "tool_call_update", "toolCallId": self.call, "status": status });
        if !result.is_empty() {
            update["content"] = words(&result);
        }
        Some((self.session.clone(), update))
    }
}

impl Agents {
    pub fn has(&self, thread: &str) -> bool {
        self.threads.contains_key(thread)
    }

    /// The session in which the user sees this thread.
    pub fn session<'a>(&'a self, thread: &'a str) -> &'a str {
        self.threads
            .get(thread)
            .map_or(thread, |agent| &agent.session)
    }

    /// What the user sees this running file change as.
    pub fn change(&self, item: &str) -> Option<&str> {
        self.changes.get(item).map(String::as_str)
    }

    /// A message of an agent is complete.
    pub fn said(&mut self, thread: &str, item: &Value) -> Vec<Update> {
        let Some(agent) = self.threads.get_mut(thread) else {
            return Vec::new();
        };
        let (id, said) = (text(item, "/id"), text(item, "/text"));
        if id.is_empty() || said.is_empty() {
            return Vec::new();
        }
        let before = agent.say();
        agent.said = Some((id.into(), said.into()));
        before.into_iter().collect()
    }

    /// The turn of an agent is over.
    pub fn ended(&mut self, thread: &str, status: &str, why: &str) -> Option<Update> {
        let agent = self.threads.get_mut(thread)?;
        agent.end(status != "completed", why)
    }

    /// A tool-like item. In a `replay` agents are over with their call.
    pub fn item(&mut self, thread: &str, item: &Value, done: bool, replay: bool) -> Vec<Update> {
        let mut updates = Vec::new();
        let kind = text(item, "/kind");
        if text(item, "/type") == "subAgentActivity"
            && matches!(kind, "completed" | "interrupted")
            && let Some(agent) = self.threads.get_mut(text(item, "/agentThreadId"))
        {
            return agent.end(kind != "completed", "").into_iter().collect();
        }
        let session = self.session(thread).to_string();
        let parent = self.threads.get(thread).map(|agent| agent.parent.clone());
        let started = self.started(thread, &session, item, done, replay);
        let Some(mut update) = tool_update(item, done) else {
            return updates;
        };
        if text(item, "/type") == "fileChange" {
            let id = text(item, "/id");
            if done {
                self.changes.remove(id);
            } else if !replay {
                self.changes
                    .insert(id.into(), text(&update, "/title").into());
            }
        }
        match started {
            Started::Known => return updates,
            Started::Running => update["status"] = "in_progress".into(),
            Started::No => {}
        }
        if let Some(parent) = parent {
            updates.extend(self.threads.get_mut(thread).and_then(Agent::say));
            if update.get("_meta").is_none() {
                update["_meta"] = about(&[]);
            }
            update["_meta"][ABOUT]["parent"] = parent.into();
        }
        updates.push((session, update));
        // Codex tells of the others when it has waited for them or closed them.
        let states = item.get("agentsStates").and_then(Value::as_object);
        if done {
            for (thread, state) in states.into_iter().flatten() {
                let failed = match text(state, "/status") {
                    "completed" | "shutdown" => false,
                    "errored" | "interrupted" | "notFound" => true,
                    _ => continue,
                };
                if let Some(agent) = self.threads.get_mut(thread) {
                    updates.extend(agent.end(failed, text(state, "/message")));
                }
            }
        }
        updates
    }

    /// Remembers an agent that this item starts, and tells what is new.
    fn started(
        &mut self,
        thread: &str,
        session: &str,
        item: &Value,
        done: bool,
        replay: bool,
    ) -> Started {
        let id = text(item, "/id");
        let threads: Vec<&str> = match (text(item, "/type"), text(item, "/tool")) {
            ("collabAgentToolCall", "spawnAgent") if done && !ended_badly(item) => {
                let threads = item["receiverThreadIds"].as_array();
                threads
                    .into_iter()
                    .flatten()
                    .filter_map(Value::as_str)
                    .collect()
            }
            ("subAgentActivity", _) if text(item, "/kind") == "started" => {
                let started = text(item, "/agentThreadId");
                match self.threads.get(started) {
                    // Codex tells it twice: at the start and the end of the item.
                    Some(agent) if agent.call != id || done => return Started::Known,
                    _ => vec![started],
                }
            }
            ("subAgentActivity", _) => return Started::Known,
            _ => return Started::No,
        };
        if replay || threads.is_empty() || id.is_empty() {
            return Started::No;
        }
        let parent = match self.threads.get(thread) {
            Some(agent) => agent.parent.clone(),
            None => id.to_string(),
        };
        for started in threads {
            self.threads.insert(
                started.to_string(),
                Agent {
                    session: session.to_string(),
                    call: id.to_string(),
                    parent: parent.clone(),
                    said: None,
                    done: false,
                },
            );
        }
        Started::Running
    }
}

enum Started {
    No,
    /// An agent that goes on after the call.
    Running,
    /// Nothing new.
    Known,
}

const ABOUT: &str = "com.subagent/tool";

fn about(facts: &[(&str, Value)]) -> Value {
    let facts = facts.iter().filter(|(_, value)| !value.is_null());
    let facts: Map<_, _> = facts
        .map(|(key, value)| (key.to_string(), value.clone()))
        .collect();
    json!({ ABOUT: facts })
}

fn words(text: &str) -> Value {
    json!([{ "type": "content", "content": { "type": "text", "text": text } }])
}

fn ended_badly(item: &Value) -> bool {
    matches!(text(item, "/status"), "failed" | "declined" | "interrupted")
        || item.get("error").is_some_and(|error| !error.is_null())
}

/// The end of an item that a resumed thread still calls running, although its
/// turn was interrupted or failed.
pub fn cut_short(item: &Value, turn: &str) -> Option<Value> {
    if text(item, "/status") != "inProgress" || !matches!(turn, "interrupted" | "failed") {
        return None;
    }
    let id = text(item, "/id");
    let mut update =
        json!({ "sessionUpdate": "tool_call_update", "toolCallId": id, "status": "failed" });
    if turn == "interrupted" {
        update["_meta"] = about(&[("stopped", true.into())]);
    }
    Some(update)
}

/// A tool-like thread item as an ACP tool call.
fn tool_update(item: &Value, done: bool) -> Option<Value> {
    let id = text(item, "/id");
    if id.is_empty() {
        return None;
    }
    let given = |name: &str| item.get(name).filter(|v| !v.is_null());
    let mut name = String::new();
    let mut agent = false;
    let mut content = None;
    let mut locations = Vec::new();
    let (title, kind, input) = match text(item, "/type") {
        "mcpToolCall" | "dynamicToolCall" => {
            let tool = text(item, "/tool");
            let title = match text(item, "/server") {
                "" => {
                    name = tool.into();
                    tool.into()
                }
                "remote" => {
                    name = format!("mcp__remote__{tool}");
                    tool.into()
                }
                server => {
                    name = format!("mcp__{server}__{tool}");
                    format!("{server}/{tool}")
                }
            };
            content = result_text(item);
            (title, tool_kind(tool), given("arguments").cloned())
        }
        "webSearch" => match text(item, "/action/url") {
            "" => {
                let query = text(item, "/query");
                let input = json!({ "query": query });
                (format!("Web search: {query}"), "fetch", Some(input))
            }
            url => (format!("Fetch {url}"), "fetch", Some(json!({ "url": url }))),
        },
        "commandExecution" => {
            let command = unwrap_shell(text(item, "/command"));
            let mut input = json!({ "command": command });
            let kind = looked(item, &mut input);
            (command, kind, Some(input))
        }
        "fileChange" => {
            name = "apply_patch".into();
            let changes = item["changes"].as_array().map_or(&[][..], Vec::as_slice);
            let mut diffs = Vec::new();
            for change in changes {
                for (diff, line) in diffs_of(change) {
                    locations.push(json!({ "path": diff["path"], "line": line }));
                    diffs.push(diff);
                }
            }
            content = (!diffs.is_empty()).then(|| diffs.into());
            (change_title(changes), "edit", None)
        }
        "contextCompaction" => ("Compress context".to_string(), "other", None),
        "collabAgentToolCall" => {
            let tool = text(item, "/tool");
            name = tool.into();
            let prompt = text(item, "/prompt");
            let title = match tool {
                "spawnAgent" => {
                    agent = true;
                    let first = prompt.trim().lines().next().unwrap_or_default();
                    match first.chars().count() {
                        0 => "Start an agent".into(),
                        1..=60 => first.to_string(),
                        _ => first.chars().take(59).chain(['…']).collect(),
                    }
                }
                "sendInput" => "Message to an agent".to_string(),
                "resumeAgent" => "Resume an agent".to_string(),
                "wait" => "Wait for agents".to_string(),
                "closeAgent" => "Close an agent".to_string(),
                tool => tool.to_string(),
            };
            let input = (!prompt.is_empty()).then(|| json!({ "prompt": prompt }));
            (title, "other", input)
        }
        "subAgentActivity" => {
            agent = true;
            (text(item, "/agentPath").to_string(), "other", None)
        }
        _ => return None,
    };
    let mut facts = vec![
        ("exitCode", item["exitCode"].clone()),
        ("durationMs", item["durationMs"].clone()),
    ];
    if !name.is_empty() {
        facts.push(("name", name.into()));
    }
    if agent {
        facts.push(("subagent", true.into()));
    }
    if done && text(item, "/status") == "declined" {
        facts.push(("rejected", true.into()));
    }
    let mut update = if done {
        let status = if ended_badly(item) {
            "failed"
        } else {
            "completed"
        };
        json!({ "sessionUpdate": "tool_call_update", "toolCallId": id, "status": status })
    } else {
        json!({ "sessionUpdate": "tool_call", "toolCallId": id, "status": "in_progress" })
    };
    // Codex knows what it searched for only in the end, and may tell of
    // an agent only then.
    if !done || matches!(text(item, "/type"), "webSearch" | "subAgentActivity") {
        update["title"] = title.into();
        update["kind"] = kind.into();
        if let Some(input) = input {
            update["rawInput"] = input;
        }
    }
    if facts.iter().any(|(_, value)| !value.is_null()) {
        update["_meta"] = about(&facts);
    }
    let shown = content.is_some();
    if let Some(content) = content {
        update["content"] = content;
    }
    if !locations.is_empty() {
        update["locations"] = locations.into();
    }
    if done
        && let Some(output) = given("result")
            .or(given("error"))
            .or_else(|| given("aggregatedOutput").filter(|output| *output != ""))
            .or_else(|| given("changes").filter(|_| !shown))
    {
        update["rawOutput"] = output.clone();
    }
    Some(update)
}

/// The command that Codex runs as `/bin/bash -lc '<command>'`. Anything but
/// one plainly quoted word after the option stays as it is.
pub fn unwrap_shell(command: &str) -> String {
    unwrapped(command).unwrap_or_else(|| command.to_string())
}

fn unwrapped(command: &str) -> Option<String> {
    let (shell, rest) = command.split_once(' ')?;
    let name = shell.rsplit_once('/').map_or(shell, |(folder, name)| {
        if folder.is_empty() || folder.starts_with('/') {
            name
        } else {
            ""
        }
    });
    if !matches!(name, "sh" | "bash" | "zsh") {
        return None;
    }
    let rest = rest.strip_prefix("-lc ").or(rest.strip_prefix("-c "))?;
    let mut inner = String::new();
    let mut quote = None;
    let mut chars = rest.chars().peekable();
    while let Some(c) = chars.next() {
        let next = chars.peek().copied();
        match c {
            _ if quote == Some(c) => quote = None,
            _ if quote == Some('\'') => inner.push(c),
            '\\' if next.is_some_and(|next| quote.is_none() || "$`\"\\".contains(next)) => {
                inner.extend(chars.next());
            }
            '\'' | '"' if quote.is_none() => quote = Some(c),
            '$' | '`' => return None,
            _ if quote.is_none() && " \t\n|&;<>()*?[#~".contains(c) => return None,
            _ => inner.push(c),
        }
    }
    (quote.is_none() && !inner.is_empty()).then_some(inner)
}

/// A command that does nothing but look at one thing is shown as that.
fn looked(item: &Value, input: &mut Value) -> &'static str {
    let Some([action]) = item["commandActions"].as_array().map(Vec::as_slice) else {
        return "execute";
    };
    let (path, query) = (text(action, "/path"), text(action, "/query"));
    let kind = match text(action, "/type") {
        "read" if !path.is_empty() => "read",
        "listFiles" => "search",
        "search" if !query.is_empty() => "search",
        _ => return "execute",
    };
    if !path.is_empty() {
        input["path"] = path.into();
    }
    if !query.is_empty() {
        input["query"] = query.into();
    }
    kind
}

/// The text that an MCP tool returned, or why it failed.
fn result_text(item: &Value) -> Option<Value> {
    let blocks = item.pointer("/result/content").and_then(Value::as_array);
    let mut texts: Vec<Value> = blocks
        .into_iter()
        .flatten()
        .filter(|block| text(block, "/type") == "text")
        .flat_map(|block| words(text(block, "/text")).as_array().cloned())
        .flatten()
        .collect();
    let error = text(item, "/error/message");
    if !error.is_empty() {
        texts = words(error).as_array().cloned().unwrap_or_default();
    }
    (!texts.is_empty()).then(|| texts.into())
}

fn change_title(changes: &[Value]) -> String {
    let [change] = changes else {
        return match changes.len() {
            0 => "Edit files".into(),
            count => format!("Edit {count} files"),
        };
    };
    let path = text(change, "/path");
    match (text(change, "/kind/type"), text(change, "/kind/move_path")) {
        ("add", _) => format!("Write {path}"),
        ("delete", _) => format!("Delete {path}"),
        (_, "") => format!("Edit {path}"),
        (_, to) => format!("Move {path} to {to}"),
    }
}

/// ACP diffs of one changed file, each with the line it starts at.
fn diffs_of(change: &Value) -> Vec<(Value, u64)> {
    let (path, diff) = (text(change, "/path"), text(change, "/diff"));
    let one = |path: &str, old: Value, new: &str| json!({ "type": "diff", "path": path, "oldText": old, "newText": new });
    match text(change, "/kind/type") {
        // These come as the content of the file.
        "add" => vec![(one(path, Value::Null, diff), 1)],
        "delete" => vec![(one(path, diff.into(), ""), 1)],
        _ => {
            let path = match text(change, "/kind/move_path") {
                "" => path,
                to => to,
            };
            let hunks = hunks(diff).into_iter();
            hunks
                .map(|hunk| (one(path, hunk.old.into(), &hunk.new), hunk.line))
                .collect()
        }
    }
}

#[derive(Default)]
struct Hunk {
    line: u64,
    old: String,
    new: String,
}

/// The changed parts in a unified diff.
fn hunks(diff: &str) -> Vec<Hunk> {
    let mut hunks: Vec<Hunk> = Vec::new();
    // How many lines the current part still has, before and after the change.
    let (mut before, mut after) = (0, 0);
    let mut last = ' ';
    for line in diff.split_inclusive('\n') {
        if before == 0 && after == 0 {
            if let Some((old, new)) = places(line) {
                (before, after) = (old.1, new.1);
                hunks.push(Hunk {
                    line: new.0.max(1),
                    ..Hunk::default()
                });
                continue;
            }
            if !line.starts_with('\\') {
                continue;
            }
        }
        let Some(hunk) = hunks.last_mut() else {
            continue;
        };
        let sign = line.chars().next().unwrap_or(' ');
        if sign == '\\' {
            // "No newline at end of file" is about the line before.
            for (text, other) in [(&mut hunk.old, '+'), (&mut hunk.new, '-')] {
                if last != other && text.ends_with('\n') {
                    text.pop();
                }
            }
            continue;
        }
        let body = line.strip_prefix([' ', '-', '+']).unwrap_or(line);
        if sign != '+' {
            hunk.old.push_str(body);
            before = before.saturating_sub(1);
        }
        if sign != '-' {
            hunk.new.push_str(body);
            after = after.saturating_sub(1);
        }
        last = sign;
    }
    hunks
}

/// Reads `@@ -1,2 +3,4 @@`: first line and number of lines on both sides.
fn places(line: &str) -> Option<((u64, u64), (u64, u64))> {
    let mut parts = line.strip_prefix("@@ ")?.split(' ');
    let mut side = |sign: char| {
        let part = parts.next()?.strip_prefix(sign)?;
        let (first, count) = part.split_once(',').unwrap_or((part, "1"));
        Some((first.parse().ok()?, count.parse().ok()?))
    };
    Some((side('-')?, side('+')?))
}
