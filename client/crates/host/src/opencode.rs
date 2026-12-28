//! Fills in what `opencode acp` leaves out, for the user's own opencode
//! (spec §8.3 and §13.10). opencode speaks ACP itself, so most messages
//! pass unchanged. Its process also serves the HTTP API that its own
//! terminal UI is built on; from there come `/undo`, `/share` and the like,
//! questions of the agent, and approvals for subagents, which its ACP side
//! drops so that they would wait for ever.
//!
//! The bridge only keeps state. The runtime sends its HTTP requests and
//! feeds it the outcomes and the server's events.

use std::collections::{HashMap, HashSet};

use serde_json::{Value, json};
use sub_wire::acp::META_DRAFT;

use crate::bridge::{Out, chunk, params, text};
use crate::jsonrpc::{INTERNAL, Msg, Raw, RpcError, decode, id_key, raw};

mod server;
pub use server::Server;

/// A request to opencode's HTTP server.
pub struct Request {
    pub token: u64,
    pub method: &'static str,
    /// With its query.
    pub path: String,
    pub body: Option<Value>,
}

/// Goes before a text that starts with a slash and is no command. opencode
/// takes any such text for one and drops it when it knows none of the name.
const LITERAL: char = '\u{200b}';

/// Commands of opencode's terminal UI that the bridge carries out: name,
/// description and input.
const OWN: &[(&str, &str, Option<&str>)] = &[
    (
        "undo",
        "Take back your last message and its file changes",
        None,
    ),
    ("redo", "Bring back what /undo took back", None),
    (
        "compact",
        "Summarize the conversation to free context",
        None,
    ),
    (
        "share",
        "Publish this conversation on the web and show its link",
        None,
    ),
    ("unshare", "Take the published conversation down", None),
    (
        "mcps",
        "List MCP servers, or switch one",
        Some("[connect | disconnect NAME]"),
    ),
    ("skills", "List skills", None),
];

/// Those that only make sense in its own terminal UI, and what to do here.
fn elsewhere(name: &str) -> Option<&'static str> {
    Some(match name {
        "connect" | "org" => {
            "Run `opencode auth login` in a terminal, then start a new conversation."
        }
        "update" => "Run `opencode upgrade` in a terminal, then start a new conversation.",
        "models" | "variants" | "agents" => {
            "Change the model, the effort or the mode in your client's settings instead."
        }
        "fork" | "timeline" | "editor" | "themes" | "timestamps" | "toggle-timestamps"
        | "thinking" | "toggle-thinking" | "warp" | "move" | "workspaces" | "debug" => {
            "Run `opencode` in a terminal to use it."
        }
        _ => return None,
    })
}

#[derive(Default)]
struct Session {
    cwd: String,
    /// The commands opencode itself offers.
    commands: HashSet<String>,
    /// Calls of the todo tool: shown as the plan instead.
    todos: HashSet<String>,
    plan: Value,
    title: String,
}

/// What a request was for.
enum Call {
    /// `/undo` and `/redo` look at the session, then at its messages.
    Look {
        prompt: Prompt,
        undo: bool,
    },
    Find {
        prompt: Prompt,
        undo: bool,
        reverted: String,
    },
    Undone {
        prompt: Prompt,
        draft: String,
    },
    Redone(Prompt),
    Shared(Prompt),
    Unshared(Prompt),
    McpChanged(Prompt),
    Mcps(Prompt),
    Skills(Prompt),
    /// An earlier session was opened.
    Opened(String),
    /// The user's answer to an ask of the session: tell them if it is lost.
    Answered(String),
}

struct Prompt {
    id: Raw,
    session: String,
}

/// Something opencode asks that its ACP side does not pass on.
enum Ask {
    Permission,
    /// How many questions there are.
    Questions(usize),
}

struct Asked {
    ask: Ask,
    /// opencode's id for it.
    request: String,
    session: String,
}

#[derive(Default)]
pub struct OpencodeBridge {
    initialize: Option<String>,
    /// Whether the client can show a question.
    forms: bool,
    /// Requests that open a session, with its folder and, if known, id.
    opening: HashMap<String, (String, String)>,
    sessions: HashMap<String, Session>,
    /// The session of the client that each subagent's session belongs to.
    children: HashMap<String, String>,
    next: u64,
    calls: HashMap<u64, Call>,
    asks: HashMap<String, Asked>,
}

impl OpencodeBridge {
    /// Handles one ACP message of the client.
    pub fn from_client(&mut self, msg: Msg) -> Out {
        let mut out = Out::default();
        let p = params(&msg);
        let session = text(&p, "/sessionId").to_string();
        let Some(id) = msg.id.clone() else {
            out.agent.push(msg);
            return out;
        };
        match msg.method.as_str() {
            "" => {
                if let Some(asked) = self.asks.remove(&id_key(&id)) {
                    self.reply_to_ask(asked, msg, &mut out);
                    return out;
                }
            }
            "initialize" => {
                self.initialize = Some(id_key(&id));
                self.forms = p.pointer("/clientCapabilities/elicitation/form").is_some();
            }
            "session/new" | "session/load" | "session/resume" => {
                let cwd = text(&p, "/cwd").to_string();
                self.opening
                    .insert(id_key(&id), (cwd.clone(), session.clone()));
                if !session.is_empty() {
                    // What it replays arrives before the answer.
                    self.open(session, cwd);
                }
            }
            "session/close" => {
                self.sessions.remove(&session);
                self.children.retain(|_, root| *root != session);
            }
            "session/prompt" => {
                self.prompt(id, session, msg, p, &mut out);
                return out;
            }
            _ => {}
        }
        out.agent.push(msg);
        out
    }

    fn open(&mut self, id: String, cwd: String) {
        self.sessions.entry(id).or_default().cwd = cwd;
    }

    /// Finds out what opencode would make of a prompt, and does better where
    /// it would drop it.
    fn prompt(&mut self, id: Raw, session: String, mut msg: Msg, mut p: Value, out: &mut Out) {
        let blocks = p["prompt"].as_array().map_or(&[][..], Vec::as_slice);
        let words: String = blocks.iter().map(|b| text(b, "/text")).collect();
        let words = words.trim();
        let known = self.sessions.get(&session);
        let (Some(line), Some(known)) = (words.strip_prefix('/'), known) else {
            return out.agent.push(msg);
        };
        let (name, args) = line.split_once(char::is_whitespace).unwrap_or((line, ""));
        let (name, args) = (name.to_string(), args.trim().to_string());
        if known.commands.contains(&name) {
            return out.agent.push(msg);
        }
        let prompt = Prompt { id, session };
        match name.as_str() {
            "compact" | "summarize" => {
                p["prompt"] = json!([{ "type": "text", "text": "/compact" }]);
                msg.params = Some(raw(&p));
                out.agent.push(msg);
            }
            "undo" | "redo" => {
                let undo = name == "undo";
                let path = self.path(&prompt.session, "");
                self.call(out, "GET", path, None, Call::Look { prompt, undo });
            }
            "share" => {
                let path = self.path(&prompt.session, "/share");
                self.call(out, "POST", path, None, Call::Shared(prompt));
            }
            "unshare" => {
                let path = self.path(&prompt.session, "/share");
                self.call(out, "DELETE", path, None, Call::Unshared(prompt));
            }
            "mcps" => {
                let switch = args.split_once(char::is_whitespace);
                match switch.map(|(verb, server)| (verb, server.trim())) {
                    Some((verb @ ("connect" | "disconnect"), server)) => {
                        let path = format!("/mcp/{}/{verb}", encode(server));
                        let path = self.within(&prompt.session, &path);
                        self.call(out, "POST", path, None, Call::McpChanged(prompt));
                    }
                    None if args.is_empty() => self.list_mcps(prompt, out),
                    _ => say(
                        out,
                        prompt,
                        "Use `/mcps`, `/mcps connect NAME` or `/mcps disconnect NAME`.",
                    ),
                }
            }
            "skills" => {
                let path = self.within(&prompt.session, "/command");
                self.call(out, "GET", path, None, Call::Skills(prompt));
            }
            name => {
                if let Some(instead) = elsewhere(name) {
                    let why = format!("`/{name}` belongs to opencode's own terminal UI. {instead}");
                    return say(out, prompt, &why);
                }
                // As in opencode's own UI, the rest is for the model.
                let first = p["prompt"].as_array_mut().and_then(|blocks| {
                    blocks
                        .iter_mut()
                        .find(|b| !text(b, "/text").trim().is_empty())
                });
                if let Some(block) = first {
                    block["text"] = format!("{LITERAL}{}", text(block, "/text")).into();
                }
                msg.params = Some(raw(&p));
                out.agent.push(msg);
            }
        }
    }

    fn list_mcps(&mut self, prompt: Prompt, out: &mut Out) {
        let path = self.within(&prompt.session, "/mcp");
        self.call(out, "GET", path, None, Call::Mcps(prompt));
    }

    fn call(
        &mut self,
        out: &mut Out,
        method: &'static str,
        path: String,
        body: Option<Value>,
        call: Call,
    ) {
        self.next += 1;
        self.calls.insert(self.next, call);
        out.http.push(Request {
            token: self.next,
            method,
            path,
            body,
        });
    }

    fn path(&self, session: &str, rest: &str) -> String {
        self.within(session, &format!("/session/{}{rest}", encode(session)))
    }

    /// `path` in the folder of a session: opencode keeps one state for each.
    fn within(&self, session: &str, path: &str) -> String {
        let cwd = self.sessions.get(session).map_or("", |s| &s.cwd);
        format!("{path}?directory={}", encode(cwd))
    }

    /// Handles one line of opencode's ACP side.
    pub fn from_agent(&mut self, line: &[u8]) -> Result<Out, String> {
        let mut out = Out::default();
        let msg = Msg::parse(line.trim_ascii())?;
        if let (Some(id), true) = (&msg.id, msg.method.is_empty()) {
            let key = id_key(id);
            if self.initialize.as_ref() == Some(&key) {
                self.initialize = None;
                out.follow = msg.error.is_none();
            }
            if let Some((cwd, loaded)) = self.opening.remove(&key) {
                let result: Value = decode(msg.result.as_deref()).unwrap_or_default();
                if msg.error.is_some() {
                    self.sessions.remove(&loaded);
                } else if loaded.is_empty() {
                    self.open(text(&result, "/sessionId").into(), cwd);
                } else {
                    let path = self.path(&loaded, "");
                    self.call(&mut out, "GET", path, None, Call::Opened(loaded));
                }
            }
        }
        if msg.method != "session/update" {
            out.client.push(msg);
            return Ok(out);
        }
        self.update(msg, &mut out);
        Ok(out)
    }

    fn update(&mut self, mut msg: Msg, out: &mut Out) {
        let mut p = params(&msg);
        let id = text(&p, "/sessionId").to_string();
        match text(&p, "/update/sessionUpdate") {
            "available_commands_update" => {
                // It may come before the answer that names the session.
                let session = self.sessions.entry(id).or_default();
                let list = p["update"]["availableCommands"].as_array_mut();
                let Some(list) = list else {
                    return out.client.push(msg);
                };
                session.commands = list.iter().map(|c| text(c, "/name").into()).collect();
                for command in list.iter_mut().filter(|c| c["input"].is_null()) {
                    // Each takes some: opencode adds it to the end of a
                    // template without a place for it.
                    let hint = match text(command, "/name") {
                        "review" => "[commit | branch | pr]",
                        _ => "[arguments]",
                    };
                    command["input"] = json!({ "hint": hint });
                }
                for (name, about, input) in OWN {
                    if !session.commands.contains(*name) {
                        let mut command = json!({ "name": name, "description": about });
                        if let Some(hint) = input {
                            command["input"] = json!({ "hint": hint });
                        }
                        list.push(command);
                    }
                }
                msg.params = Some(raw(&p));
            }
            "tool_call" | "tool_call_update" => {
                let Some(session) = self.sessions.get_mut(&id) else {
                    return out.client.push(msg);
                };
                let update = &p["update"];
                let call = text(update, "/toolCallId");
                // Replayed, it has another title.
                if text(update, "/sessionUpdate") == "tool_call"
                    && (text(update, "/title") == "todowrite"
                        || update.pointer("/rawInput/todos").is_some())
                {
                    session.todos.insert(call.into());
                }
                if session.todos.contains(call) {
                    let todos = update
                        .pointer("/rawOutput/metadata/todos")
                        .or_else(|| update.pointer("/rawInput/todos"))
                        .and_then(Value::as_array);
                    if let Some(todos) = todos {
                        let plan = plan(todos);
                        if session.plan != plan {
                            session.plan = plan.clone();
                            out.update(&id, plan);
                        }
                    }
                    return;
                }
            }
            "user_message_chunk" => {
                if let Some(said) = text(&p, "/update/content/text").strip_prefix(LITERAL) {
                    p["update"]["content"]["text"] = said.into();
                    msg.params = Some(raw(&p));
                }
            }
            _ => {}
        }
        out.client.push(msg);
    }

    /// Handles the outcome of a request.
    pub fn answered(&mut self, token: u64, outcome: Result<Value, String>) -> Out {
        let mut out = Out::default();
        let Some(call) = self.calls.remove(&token) else {
            return out;
        };
        let v = match (outcome, call) {
            (Ok(v), call) => (v, call),
            (Err(_), Call::Opened(_)) => return out,
            (Err(why), Call::Answered(session)) => {
                let why = format!("opencode did not get your answer: {why}");
                out.update(&session, chunk("agent_message_chunk", &why));
                return out;
            }
            (
                Err(why),
                Call::Look { prompt, .. }
                | Call::Find { prompt, .. }
                | Call::Undone { prompt, .. }
                | Call::Redone(prompt)
                | Call::Shared(prompt)
                | Call::Unshared(prompt)
                | Call::McpChanged(prompt)
                | Call::Mcps(prompt)
                | Call::Skills(prompt),
            ) => {
                out.fail(
                    prompt.id,
                    RpcError::new(INTERNAL, format!("opencode: {why}")),
                );
                return out;
            }
        };
        self.done(v.1, v.0, &mut out);
        out
    }

    fn done(&mut self, call: Call, v: Value, out: &mut Out) {
        match call {
            Call::Look { prompt, undo } => {
                let reverted = text(&v, "/revert/messageID").to_string();
                if reverted.is_empty() && !undo {
                    return say(out, prompt, "There is nothing to redo.");
                }
                let path = self.path(&prompt.session, "/message");
                let call = Call::Find {
                    prompt,
                    undo,
                    reverted,
                };
                self.call(out, "GET", path, None, call);
            }
            Call::Find {
                prompt,
                undo,
                reverted,
            } => {
                // Ids sort by age.
                let mut typed = v.as_array().into_iter().flatten().filter(|m| typed(m));
                let id = |m: &Value| text(m, "/info/id").to_string();
                let path = self.path(&prompt.session, "/revert");
                if undo {
                    let Some(last) = typed.rfind(|m| reverted.is_empty() || id(m) < reverted)
                    else {
                        return say(out, prompt, "There is nothing to undo.");
                    };
                    let body = Some(json!({ "messageID": id(last) }));
                    let draft = draft(last);
                    self.call(out, "POST", path, body, Call::Undone { prompt, draft });
                } else if let Some(next) = typed.find(|m| id(m) > reverted) {
                    let body = Some(json!({ "messageID": id(next) }));
                    self.call(out, "POST", path, body, Call::Redone(prompt));
                } else {
                    let path = self.path(&prompt.session, "/unrevert");
                    self.call(out, "POST", path, None, Call::Redone(prompt));
                }
            }
            Call::Undone { prompt, draft } => {
                let files = match v["summary"]["files"].as_u64().unwrap_or(0) {
                    0 => "No file changes were recorded.".to_string(),
                    1 => "1 file is back as it was.".to_string(),
                    n => format!("{n} files are back as they were."),
                };
                let what = format!("Took back your last message. {files} `/redo` brings it back.");
                out.update(&prompt.session, chunk("agent_message_chunk", &what));
                let mut result = json!({ "stopReason": "end_turn" });
                if !draft.is_empty() {
                    result["_meta"] = json!({ META_DRAFT: draft });
                }
                out.reply(prompt.id, result);
            }
            Call::Redone(prompt) => {
                let what = match text(&v, "/revert/messageID") {
                    "" => "Everything is back, with its file changes.",
                    _ => "Brought back one message with its file changes. `/redo` goes on.",
                };
                say(out, prompt, what);
            }
            Call::Shared(prompt) => {
                let what = match text(&v, "/share/url") {
                    "" => "opencode gave no link.".to_string(),
                    url => format!(
                        "Anyone with this link can read the conversation: {url}\n\n`/unshare` takes it down."
                    ),
                };
                say(out, prompt, &what);
            }
            Call::Unshared(prompt) => say(out, prompt, "The conversation is no longer published."),
            Call::McpChanged(prompt) => self.list_mcps(prompt, out),
            Call::Mcps(prompt) => {
                let servers = v.as_object().into_iter().flatten();
                let lines: Vec<_> = servers
                    .map(|(name, server)| {
                        let status = text(server, "/status").replace('_', " ");
                        match text(server, "/error") {
                            "" => format!("- `{name}`: {status}"),
                            why => format!("- `{name}`: {status} ({why})"),
                        }
                    })
                    .collect();
                say(out, prompt, &list(lines, "No MCP servers are configured."));
            }
            Call::Skills(prompt) => {
                let commands = v.as_array().into_iter().flatten();
                let lines: Vec<_> = commands
                    .filter(|c| text(c, "/source") == "skill")
                    .map(|c| format!("- `/{}`: {}", text(c, "/name"), text(c, "/description")))
                    .collect();
                say(out, prompt, &list(lines, "No skills are installed."));
            }
            Call::Opened(session) => {
                self.title(&session, &v, out);
                if !text(&v, "/revert/messageID").is_empty() {
                    let what = "The end of this conversation was taken back with `/undo`. `/redo` brings it back; your next message removes it.";
                    out.update(&session, chunk("agent_message_chunk", what));
                }
            }
            Call::Answered(_) => {}
        }
    }

    /// Handles one event of opencode's server.
    pub fn event(&mut self, event: &Value) -> Out {
        let mut out = Out::default();
        let event = event.get("payload").unwrap_or(event);
        let p = &event["properties"];
        let session = text(p, "/sessionID");
        match text(event, "/type") {
            "session.created" | "session.updated" => {
                let info = &p["info"];
                let (id, parent) = (text(info, "/id"), text(info, "/parentID"));
                if self.sessions.contains_key(id) {
                    self.title(id, info, &mut out);
                } else if let Some(root) = self.root(parent) {
                    self.children.insert(id.into(), root);
                }
            }
            // For the session itself its ACP side asks.
            "permission.asked" => {
                if let Some(root) = self.children.get(session).cloned() {
                    self.ask_permission(root, p, &mut out);
                }
            }
            "question.asked" => {
                if let Some(root) = self.root(session) {
                    if self.forms {
                        self.ask_questions(root, p, &mut out);
                    } else {
                        self.cannot_ask(root, p, &mut out);
                    }
                }
            }
            "permission.replied" | "question.replied" | "question.rejected" => {
                let request = text(p, "/requestID");
                let mut settled = None;
                self.asks.retain(|key, asked| {
                    let open = asked.request != request;
                    if !open {
                        settled = Some(key.clone());
                    }
                    open
                });
                if let Some(id) = settled.as_deref().and_then(|key| key.strip_prefix("s:")) {
                    let params = json!({ "requestId": id });
                    out.client
                        .push(Msg::notification("$/cancel_request", raw(&params)));
                }
            }
            _ => {}
        }
        out
    }

    fn root(&self, session: &str) -> Option<String> {
        if self.sessions.contains_key(session) {
            return Some(session.into());
        }
        self.children.get(session).cloned()
    }

    /// opencode names a session after its first turn.
    fn title(&mut self, id: &str, info: &Value, out: &mut Out) {
        let title = text(info, "/title");
        let Some(session) = self.sessions.get_mut(id) else {
            return;
        };
        if title.is_empty() || title.starts_with("New session - ") || session.title == title {
            return;
        }
        session.title = title.into();
        let update = json!({ "sessionUpdate": "session_info_update", "title": title });
        out.update(id, update);
    }

    fn ask(&mut self, method: &str, params: Value, asked: Asked, out: &mut Out) {
        self.next += 1;
        let id = raw(&format!("opencode-ask-{}", self.next));
        self.asks.insert(id_key(&id), asked);
        out.client.push(Msg::request(id, method, raw(&params)));
    }

    fn ask_permission(&mut self, session: String, p: &Value, out: &mut Out) {
        let (request, kind) = (text(p, "/id"), text(p, "/permission"));
        let patterns: Vec<_> = p["patterns"]
            .as_array()
            .into_iter()
            .flatten()
            .filter_map(Value::as_str)
            .collect();
        let command = text(p, "/metadata/command");
        let what = if command.is_empty() {
            patterns.join(", ")
        } else {
            command.into()
        };
        let mut call = json!({
            "toolCallId": request,
            "title": format!("Subagent: {kind} {what}").trim_end(),
            "kind": match kind {
                "bash" => "execute",
                "edit" => "edit",
                "read" | "external_directory" => "read",
                "glob" | "grep" => "search",
                "webfetch" | "websearch" => "fetch",
                _ => "other",
            },
            "status": "pending",
            "rawInput": p["metadata"],
        });
        let diff = text(p, "/metadata/diff");
        if !diff.is_empty() {
            let content = json!({ "type": "text", "text": format!("```diff\n{diff}\n```") });
            call["content"] = json!([{ "type": "content", "content": content }]);
        }
        let params = json!({
            "sessionId": session,
            "toolCall": call,
            // As its ACP side puts them.
            "options": [
                { "optionId": "once", "kind": "allow_once", "name": "Allow once" },
                { "optionId": "always", "kind": "allow_always", "name": "Always allow" },
                { "optionId": "reject", "kind": "reject_once", "name": "Reject" },
            ],
        });
        let asked = Asked {
            ask: Ask::Permission,
            request: request.into(),
            session,
        };
        self.ask("session/request_permission", params, asked, out);
    }

    fn ask_questions(&mut self, session: String, p: &Value, out: &mut Out) {
        let questions = p["questions"].as_array().map_or(&[][..], Vec::as_slice);
        let mut fields = json!({});
        for (i, q) in questions.iter().enumerate() {
            // The names that say to the client that these are questions and
            // belong together.
            let name = format!("question_{i}");
            let options: Vec<_> = q["options"]
                .as_array()
                .into_iter()
                .flatten()
                .map(|o| {
                    let label = text(o, "/label");
                    json!({ "const": label, "title": label, "description": text(o, "/description") })
                })
                .collect();
            let mut field =
                json!({ "title": text(q, "/header"), "description": text(q, "/question") });
            if options.is_empty() {
                field["type"] = "string".into();
                fields[name] = field;
                continue;
            }
            if q["multiple"] == true {
                field["type"] = "array".into();
                field["items"] = json!({ "anyOf": options });
            } else {
                field["type"] = "string".into();
                field["oneOf"] = options.into();
            }
            if q["custom"] != false {
                fields[format!("{name}_custom")] = json!({ "type": "string", "title": "Other" });
            }
            fields[name] = field;
        }
        let message = match questions {
            [question] => text(question, "/question"),
            _ => "Please answer these questions",
        };
        let params = json!({
            "sessionId": session,
            "mode": "form",
            "message": message,
            "requestedSchema": { "type": "object", "properties": fields },
        });
        let asked = Asked {
            ask: Ask::Questions(questions.len()),
            request: text(p, "/id").into(),
            session,
        };
        self.ask("elicitation/create", params, asked, out);
    }

    /// Refusing a question would end the turn, and the user would never see
    /// what it was.
    fn cannot_ask(&mut self, session: String, p: &Value, out: &mut Out) {
        let count = p["questions"].as_array().map_or(0, Vec::len);
        let answer = "(The user cannot be asked this way. Ask in your reply instead.)";
        let body = json!({ "answers": vec![[answer]; count] });
        let path = format!("/question/{}/reply", encode(text(p, "/id")));
        let path = self.within(&session, &path);
        self.call(out, "POST", path, Some(body), Call::Answered(session));
    }

    /// Gives opencode the user's answer. Anything but a clear yes is a no.
    fn reply_to_ask(&mut self, asked: Asked, msg: Msg, out: &mut Out) {
        let result: Value = msg
            .outcome()
            .ok()
            .and_then(|r| decode(Some(&r)))
            .unwrap_or_default();
        let request = encode(&asked.request);
        let (path, body) = match asked.ask {
            Ask::Permission => {
                let reply = match text(&result, "/outcome/outcome") {
                    "selected" => text(&result, "/outcome/optionId"),
                    _ => "",
                };
                let reply = match reply {
                    "once" | "always" => reply,
                    _ => "reject",
                };
                let body = json!({ "reply": reply });
                (format!("/permission/{request}/reply"), Some(body))
            }
            Ask::Questions(count) if text(&result, "/action") == "accept" => {
                let answers: Vec<_> = (0..count)
                    .map(|i| given(&result["content"], &format!("question_{i}")))
                    .collect();
                let body = json!({ "answers": answers });
                (format!("/question/{request}/reply"), Some(body))
            }
            Ask::Questions(_) => (format!("/question/{request}/reject"), None),
        };
        let path = self.within(&asked.session, &path);
        self.call(out, "POST", path, body, Call::Answered(asked.session));
    }
}

/// Everything chosen or typed for one question.
fn given(content: &Value, name: &str) -> Vec<String> {
    let custom = &content[format!("{name}_custom")];
    let chosen = match &content[name] {
        Value::Array(many) => many.iter().collect(),
        one => vec![one],
    };
    let all = chosen.into_iter().chain([custom]);
    all.filter_map(Value::as_str)
        .filter(|a| !a.is_empty())
        .map(String::from)
        .collect()
}

/// Answers a prompt with a text of our own.
fn say(out: &mut Out, prompt: Prompt, what: &str) {
    out.update(&prompt.session, chunk("agent_message_chunk", what));
    out.reply(prompt.id, json!({ "stopReason": "end_turn" }));
}

fn list(lines: Vec<String>, none: &str) -> String {
    if lines.is_empty() {
        return none.into();
    }
    lines.join("\n")
}

/// Whether a message is the user's and not one opencode wrote for itself,
/// such as the one that makes the model go on after a subagent.
fn typed(message: &Value) -> bool {
    let parts = message["parts"].as_array();
    text(message, "/info/role") == "user"
        && parts.is_some_and(|parts| parts.iter().any(|part| part["synthetic"] != true))
}

/// The text of a message, to edit and send again.
fn draft(message: &Value) -> String {
    let parts = message["parts"].as_array().into_iter().flatten();
    let words: String = parts
        .filter(|part| part["type"] == "text" && part["synthetic"] != true)
        .map(|part| text(part, "/text"))
        .collect();
    words.strip_prefix(LITERAL).unwrap_or(&words).to_string()
}

fn plan(todos: &[Value]) -> Value {
    let entries: Vec<_> = todos
        .iter()
        // ACP has no word for what will not be done.
        .filter(|todo| todo["status"] != "cancelled")
        .map(|todo| {
            let status = match text(todo, "/status") {
                status @ ("in_progress" | "completed") => status,
                _ => "pending",
            };
            let priority = match text(todo, "/priority") {
                priority @ ("high" | "low") => priority,
                _ => "medium",
            };
            json!({ "content": text(todo, "/content"), "priority": priority, "status": status })
        })
        .collect();
    json!({ "sessionUpdate": "plan", "entries": entries })
}

/// Percent-encodes one segment of a path or value of a query.
fn encode(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    for byte in text.bytes() {
        match byte {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'.' | b'_' | b'~' => {
                out.push(byte.into());
            }
            _ => out.push_str(&format!("%{byte:02X}")),
        }
    }
    out
}

#[cfg(test)]
#[path = "opencode_tests.rs"]
mod tests;
