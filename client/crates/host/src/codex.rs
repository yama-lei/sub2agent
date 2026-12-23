//! Translates between ACP and the JSON-RPC of `codex app-server`, for the
//! user's own codex (spec §8.3 and §13.10). The bridge only keeps state; the
//! runtime delivers what it returns.

use std::collections::{HashMap, HashSet};
use std::path::Path;

use serde_json::{Value, json};

use crate::jsonrpc::{
    INTERNAL, INVALID_PARAMS, INVALID_REQUEST, METHOD_NOT_FOUND, Msg, Raw, RpcError, decode,
    id_key, raw,
};

mod items;
use items::{Agents, Update};

/// What one message led to.
#[derive(Default)]
pub struct Out {
    pub agent: Vec<Msg>,
    pub client: Vec<Msg>,
}

/// An app-server request that waits for its response. The `Raw` is the id of
/// the ACP request behind it.
enum Call {
    Initialize(Raw),
    Start(Raw),
    Resume(Raw),
    Turn { thread: String },
    Interrupt,
    Models(String),
    List(Raw, String, bool),
}

struct Turn {
    /// The turn/start call, which tells this turn from a later one.
    call: u64,
    prompt: Raw,
    /// Empty until codex names the turn.
    id: String,
    cancel: bool,
    /// Streamed text per agent message. None once the item has completed.
    messages: HashMap<String, Option<String>>,
}

impl Turn {
    /// Codex may deliver some or all of a message only at item/completed.
    /// ACP chunks are append-only. Add only a verified continuation.
    fn message_chunk<'a>(&mut self, params: &'a Value, done: bool) -> Option<&'a str> {
        let (item, body) = if done {
            (text(params, "/item/id"), text(params, "/item/text"))
        } else {
            (text(params, "/itemId"), text(params, "/delta"))
        };
        if item.is_empty() || (!self.id.is_empty() && self.id != text(params, "/turnId")) {
            return None;
        }
        let prefix = self
            .messages
            .entry(item.into())
            .or_insert_with(|| Some(String::new()));
        if done {
            return body.strip_prefix(&prefix.take()?);
        }
        let prefix = prefix.as_mut()?;
        if prefix.len() < crate::jsonrpc::MAX_MESSAGE_BYTES {
            prefix.push_str(body);
        }
        Some(body)
    }
}

/// A question of codex that waits for the user.
enum Ask {
    /// A tool of the `remote` MCP server.
    Tool {
        request: Raw,
        tool: (String, String),
    },
    /// A command or a file change.
    Harness {
        request: Raw,
    },
    Questions {
        request: Raw,
        keys: Vec<String>,
    },
}

pub struct CodexBridge {
    settings: HashMap<String, Settings>,
    agents: Agents,
    version: String,
    next: u64,
    calls: HashMap<u64, Call>,
    /// Running turns by thread.
    turns: HashMap<String, Turn>,
    asks: HashMap<String, Ask>,
    /// Thread and tool pairs the user always allows.
    always: HashSet<(String, String)>,
}

/// The string at a JSON pointer, or an empty one.
fn text<'a>(value: &'a Value, pointer: &str) -> &'a str {
    value
        .pointer(pointer)
        .and_then(Value::as_str)
        .unwrap_or_default()
}

fn params(msg: &Msg) -> Value {
    decode(msg.params.as_deref()).unwrap_or_default()
}

impl Out {
    fn reply(&mut self, id: Raw, result: Value) {
        self.client.push(Msg::answer(id, Ok(raw(&result))));
    }

    fn fail(&mut self, id: Raw, error: RpcError) {
        self.client.push(Msg::answer(id, Err(error)));
    }

    fn update(&mut self, thread: &str, update: Value) {
        let params = json!({ "sessionId": thread, "update": update });
        self.client
            .push(Msg::notification("session/update", raw(&params)));
    }

    fn updates(&mut self, updates: impl IntoIterator<Item = Update>) {
        for (session, update) in updates {
            self.update(&session, update);
        }
    }

    fn answer_codex(&mut self, id: Raw, result: Value) {
        self.agent.push(Msg::answer(id, Ok(raw(&result))));
    }
}

impl CodexBridge {
    pub fn new(version: &str) -> Self {
        Self {
            settings: HashMap::new(),
            agents: Agents::default(),
            version: version.into(),
            next: 0,
            calls: HashMap::new(),
            turns: HashMap::new(),
            asks: HashMap::new(),
            always: HashSet::new(),
        }
    }

    fn call(&mut self, out: &mut Out, method: &str, params: Value, call: Call) -> u64 {
        self.next += 1;
        self.calls.insert(self.next, call);
        out.agent
            .push(Msg::request(raw(&self.next), method, raw(&params)));
        self.next
    }

    /// Handles one ACP message.
    pub fn from_client(&mut self, msg: Msg) -> Out {
        let mut out = Out::default();
        let p = params(&msg);
        let Some(id) = msg.id.clone() else {
            if msg.method == "session/cancel" {
                self.cancel(text(&p, "/sessionId"), &mut out);
            }
            return out;
        };
        let session = text(&p, "/sessionId").to_string();
        match msg.method.as_str() {
            "" => {
                if let Some(ask) = self.asks.remove(&id_key(&id)) {
                    self.answered(ask, msg, &mut out);
                }
            }
            "initialize" => {
                let params = json!({
                    "clientInfo": { "name": "sub2agent", "title": "sub2agent", "version": self.version },
                    "capabilities": { "experimentalApi": true },
                });
                self.call(&mut out, "initialize", params, Call::Initialize(id));
            }
            "session/new" => match thread_folder(&p) {
                Ok(params) => {
                    self.call(&mut out, "thread/start", params, Call::Start(id));
                }
                Err(error) => out.fail(id, error),
            },
            "session/load" | "session/resume" => match thread_folder(&p) {
                _ if session.is_empty() => {
                    out.fail(id, RpcError::new(INVALID_PARAMS, "sessionId is required"));
                }
                Ok(mut params) => {
                    params["threadId"] = session.into();
                    self.call(&mut out, "thread/resume", params, Call::Resume(id));
                }
                Err(error) => out.fail(id, error),
            },
            "session/set_config_option" => {
                let key = text(&p, "/configId");
                let val = text(&p, "/value");
                if let Some(cfg) = self.settings.get_mut(&session)
                    && !self.turns.contains_key(&session)
                    && cfg.change(key, val)
                {
                    out.reply(id, json!({"configOptions":cfg.options()}));
                } else {
                    out.fail(
                        id,
                        RpcError::new(INVALID_PARAMS, "invalid option or busy session"),
                    );
                }
            }
            "session/prompt" => {
                let input = codex_input(p.get("prompt").and_then(Value::as_array));
                if input.is_empty() {
                    out.fail(id, RpcError::new(INVALID_PARAMS, "prompt has no text"));
                } else if self.turns.contains_key(&session) {
                    let why = "a prompt is already running in this session";
                    out.fail(id, RpcError::new(INVALID_REQUEST, why));
                } else {
                    let mut params = json!({ "threadId": session, "input": input });
                    let mut method = "turn/start";
                    if let Some([block]) = p["prompt"].as_array().map(Vec::as_slice)
                        && block["type"] == "text"
                    {
                        let line = text(block, "/text").trim();
                        let (cmd, args) = line.split_once(' ').unwrap_or((line, ""));
                        match cmd {
                            "/compact" if args.is_empty() => {
                                method = "thread/compact/start";
                                params = json!({"threadId":session});
                            }
                            "/review" => {
                                method = "review/start";
                                params = json!({"threadId":session,"delivery":"inline","target":review_target(args)});
                            }
                            "/skills" | "/mcp" if args.is_empty() => {
                                let skills = cmd == "/skills";
                                self.call(
                                    &mut out,
                                    if skills {
                                        "skills/list"
                                    } else {
                                        "mcpServerStatus/list"
                                    },
                                    json!({}),
                                    Call::List(id, session, skills),
                                );
                                return out;
                            }
                            "/skills" => {
                                let (name, body) = args.split_once(' ').unwrap_or((args, ""));
                                let Some(path) =
                                    self.settings.get(&session).and_then(|c| c.skills.get(name))
                                else {
                                    out.fail(
                                        id,
                                        RpcError::new(
                                            INVALID_PARAMS,
                                            "run /skills and select a listed skill",
                                        ),
                                    );
                                    return out;
                                };
                                params["input"] = json!([{"type":"text","text":format!("${name} {body}"),"text_elements":[]},{"type":"skill","name":name,"path":path}]);
                            }
                            "/plan" => {
                                let Some(cfg) = self
                                    .settings
                                    .get_mut(&session)
                                    .filter(|c| !c.model.is_empty())
                                else {
                                    out.fail(
                                        id,
                                        RpcError::new(INVALID_PARAMS, "Plan mode unavailable"),
                                    );
                                    return out;
                                };
                                cfg.plan = args != "off";
                                out.update(&session,json!({"sessionUpdate":"config_option_update","configOptions":cfg.options()}));
                                if args.is_empty() || args == "off" {
                                    out.reply(id, json!({"stopReason":"end_turn"}));
                                    return out;
                                }
                                params["input"][0]["text"] = args.into();
                            }
                            "/init" if args.is_empty() => {
                                params["input"][0]["text"] = INIT.into();
                            }
                            "/mcp" | "/compact" | "/init" => {
                                out.fail(
                                    id,
                                    RpcError::new(INVALID_PARAMS, "unsupported command arguments"),
                                );
                                return out;
                            }
                            _ => {}
                        }
                    }
                    if method == "turn/start"
                        && let Some(cfg) = self.settings.get(&session)
                        && !cfg.model.is_empty()
                    {
                        params["collaborationMode"] = json!({"mode":if cfg.plan{"plan"}else{"default"},"settings":{"model":cfg.model,"reasoning_effort":cfg.effort,"developer_instructions":null}});
                    }
                    let thread = session.clone();
                    let call = self.call(&mut out, method, params, Call::Turn { thread });
                    let turn = Turn {
                        call,
                        prompt: id,
                        id: String::new(),
                        cancel: false,
                        messages: HashMap::new(),
                    };
                    self.turns.insert(session, turn);
                }
            }
            "session/close" => out.reply(id, json!({})),
            method => {
                let why = format!("codex over ACP: {method} is not supported");
                out.fail(id, RpcError::new(METHOD_NOT_FOUND, why));
            }
        }
        out
    }

    /// Interrupts the running turn, or marks it until codex has named it.
    fn cancel(&mut self, thread: &str, out: &mut Out) {
        let Some(turn) = self.turns.get_mut(thread) else {
            return;
        };
        turn.cancel = true;
        if !turn.id.is_empty() {
            let params = json!({ "threadId": thread, "turnId": turn.id });
            self.call(out, "turn/interrupt", params, Call::Interrupt);
        }
    }

    /// Handles one line from app-server.
    pub fn from_agent(&mut self, line: &[u8]) -> Result<Out, String> {
        let mut out = Out::default();
        let msg = parse(line)?;
        let Some(id) = msg.id.clone() else {
            self.notification(&msg, &mut out);
            return Ok(out);
        };
        if msg.method.is_empty() {
            let call = id.get().parse().ok().and_then(|n: u64| {
                let call = self.calls.remove(&n)?;
                Some((n, call))
            });
            if let Some((n, call)) = call {
                self.response(n, call, msg, &mut out);
            }
        } else if msg.method == "item/tool/requestUserInput" {
            let p = params(&msg);
            let thread = self.agents.session(text(&p, "/threadId"));
            let mut props = json!({});
            let mut keys: Vec<String> = Vec::new();
            let questions = p["questions"].as_array().map_or(&[][..], Vec::as_slice);
            for q in questions {
                let k = text(q, "/id");
                if k.is_empty() || q["isSecret"] == true || keys.iter().any(|known| known == k) {
                    keys.clear();
                    break;
                }
                // The names that say to the editor that these are questions
                // and belong together.
                let name = format!("question_{}", keys.len());
                props[&name] = json!({"type":"string","title":text(q,"/header"),"description":text(q,"/question")});
                let options = q["options"].as_array().map_or(&[][..], Vec::as_slice);
                let options: Vec<_> = options
                    .iter()
                    .map(|o| {
                        let label = text(o, "/label");
                        json!({"const":label,"title":label,"description":text(o,"/description")})
                    })
                    .collect();
                if !options.is_empty() {
                    props[&name]["oneOf"] = options.into();
                    if q["isOther"] == true {
                        props[format!("{name}_custom")] = json!({"type":"string","title":"Other"});
                    }
                }
                keys.push(k.to_string());
            }
            let message = match questions {
                [question] => text(question, "/question"),
                _ => "Please answer these questions",
            };
            if keys.is_empty() || !self.turns.contains_key(thread) {
                out.answer_codex(id, json!({"answers":{}}));
            } else {
                self.next += 1;
                let aid = raw(&format!("codex-form-{}", self.next));
                let form = json!({"sessionId":thread,"mode":"form","message":message,"requestedSchema":{"type":"object","properties":props}});
                self.asks
                    .insert(id_key(&aid), Ask::Questions { request: id, keys });
                out.client
                    .push(Msg::request(aid, "elicitation/create", raw(&form)));
            }
        } else if !self.ask_tool(&id, &msg, &mut out) && !self.ask_harness(&id, &msg, &mut out) {
            out.agent.push(refusal(id, &msg.method));
        }
        Ok(out)
    }

    fn response(&mut self, n: u64, call: Call, msg: Msg, out: &mut Out) {
        let outcome = msg.outcome();
        let result = |r: &Raw| decode::<Value>(Some(r)).unwrap_or_default();
        match (call, outcome) {
            (Call::Interrupt, _) => {}
            (Call::Turn { thread }, outcome) => {
                let this = self.turns.get_mut(&thread).filter(|t| t.call == n);
                let Some(turn) = this else {
                    return; // it has ended already
                };
                match outcome {
                    Ok(r) => {
                        if !turn.id.is_empty() {
                            return;
                        }
                        turn.id = text(&result(&r), "/turn/id").into();
                        if turn.cancel {
                            self.cancel(&thread, out);
                        }
                    }
                    Err(error) => {
                        if let Some(turn) = self.turns.remove(&thread) {
                            out.fail(turn.prompt, error);
                        }
                    }
                }
            }
            (Call::Initialize(id) | Call::Start(id) | Call::Resume(id), Err(error)) => {
                out.fail(id, error);
            }
            (Call::Initialize(id), Ok(_)) => {
                out.agent
                    .push(Msg::notification("initialized", raw(&json!({}))));
                let caps = json!({
                    "loadSession": true,
                    "promptCapabilities": { "image": true, "audio": false, "embeddedContext": true },
                });
                out.reply(
                    id,
                    json!({
                        "protocolVersion": 1,
                        "agentCapabilities": caps,
                        "agentInfo": { "name": "codex (sub2agent)", "version": self.version },
                        "authMethods": [],
                    }),
                );
            }
            (Call::Start(id), Ok(r)) => match text(&result(&r), "/thread/id") {
                "" => {
                    let why = "codex: thread/start returned no thread";
                    out.fail(id, RpcError::new(INTERNAL, why));
                }
                thread => {
                    out.reply(id, json!({ "sessionId": thread }));
                    self.setup(thread, &result(&r), out);
                }
            },
            (Call::Resume(id), Ok(r)) => {
                let v = result(&r);
                let thread = text(&v, "/thread/id");
                for turn in v["thread"]["turns"].as_array().into_iter().flatten() {
                    for item in turn["items"].as_array().into_iter().flatten() {
                        for done in [false, true] {
                            out.updates(self.agents.item(thread, item, done, true));
                        }
                        match text(item, "/type") {
                            "exitedReviewMode" => out.update(
                                thread,
                                chunk("agent_message_chunk", text(item, "/review")),
                            ),
                            "agentMessage" => out
                                .update(thread, chunk("agent_message_chunk", text(item, "/text"))),
                            "userMessage" => {
                                for c in item["content"]
                                    .as_array()
                                    .into_iter()
                                    .flatten()
                                    .filter(|c| c["type"] == "text")
                                {
                                    out.update(
                                        thread,
                                        chunk("user_message_chunk", text(c, "/text")),
                                    );
                                }
                            }
                            _ => {}
                        }
                    }
                }
                self.setup(thread, &v, out);
                out.reply(id, json!({}));
            }
            (Call::Models(thread), Ok(r)) => {
                if let Some(cfg) = self.settings.get_mut(&thread) {
                    cfg.models = result(&r)["data"].as_array().cloned().unwrap_or_default();
                    out.update(&thread,json!({"sessionUpdate":"config_option_update","configOptions":cfg.options()}));
                }
            }
            (Call::Models(_), Err(_)) => {}
            (Call::List(id, _, _), Err(e)) => out.fail(id, e),
            (Call::List(id, thread, skills), Ok(r)) => {
                let v = result(&r);
                let mut lines = vec![];
                if let Some(cfg) = self.settings.get_mut(&thread) {
                    if skills {
                        cfg.skills.clear();
                    }
                    for entry in v["data"].as_array().into_iter().flatten() {
                        if skills {
                            for skill in entry["skills"]
                                .as_array()
                                .into_iter()
                                .flatten()
                                .filter(|s| s["enabled"] != false)
                            {
                                let name = text(skill, "/name");
                                cfg.skills.insert(name.into(), text(skill, "/path").into());
                                lines.push(format!(
                                    "/skills {name} — {}",
                                    text(skill, "/description")
                                ));
                            }
                        } else {
                            let names = entry["tools"]
                                .as_object()
                                .into_iter()
                                .flat_map(|o| o.keys().cloned())
                                .collect::<Vec<_>>();
                            lines.push(format!("{} — {}", text(entry, "/name"), names.join(", ")));
                        }
                    }
                }
                if lines.is_empty() {
                    lines.push("No entries available.".into());
                }
                out.update(&thread, chunk("agent_message_chunk", &lines.join("\n")));
                out.reply(id, json!({"stopReason":"end_turn"}));
            }
        }
    }

    /// Puts codex's approval of a `remote` MCP tool to the user. False for
    /// any other request.
    fn ask_tool(&mut self, request: &Raw, msg: &Msg, out: &mut Out) -> bool {
        let p = params(msg);
        // An agent of codex asks where the user can see it.
        let thread = self.agents.session(text(&p, "/threadId")).to_string();
        let thread = thread.as_str();
        let name = text(&p, "/_meta/tool_name");
        if msg.method != "mcpServer/elicitation/request"
            || text(&p, "/serverName") != "remote"
            || text(&p, "/_meta/codex_approval_kind") != "mcp_tool_call"
            || name.is_empty()
            || thread.is_empty()
        {
            return false;
        }
        let tool = (thread.to_string(), name.to_string());
        if self.always.contains(&tool) {
            out.answer_codex(request.clone(), elicited("accept"));
            return true;
        }
        let input = p.pointer("/_meta/tool_params").filter(|v| !v.is_null());
        let call = json!({
            "title": format!("Run {name} on your machine"),
            "kind": tool_kind(name),
            "rawInput": input.cloned().unwrap_or_else(|| json!({})),
        });
        let always = format!("Always allow {name} in this session");
        let ask = Ask::Tool {
            request: request.clone(),
            tool,
        };
        self.ask(thread, call, &always, ask, out);
        true
    }

    /// Puts codex's own question about a command or a file change to the
    /// user: the harness decides when to ask, sub only carries it.
    fn ask_harness(&mut self, request: &Raw, msg: &Msg, out: &mut Out) -> bool {
        let p = params(msg);
        let thread = self.agents.session(text(&p, "/threadId")).to_string();
        let (thread, item) = (thread.as_str(), text(&p, "/itemId"));
        if thread.is_empty() || item.is_empty() {
            return false;
        }
        let command = text(&p, "/command");
        let (title, kind, fields): (String, _, &[&str]) = match msg.method.as_str() {
            "item/commandExecution/requestApproval" => {
                let title = match command {
                    "" => "Run a command".into(),
                    command => format!("Run {command}"),
                };
                (title, "execute", &["command", "cwd", "reason"])
            }
            "item/fileChange/requestApproval" => (
                "Apply file changes".into(),
                "edit",
                &["grantRoot", "reason"],
            ),
            _ => return false,
        };
        let input: serde_json::Map<_, _> = fields
            .iter()
            .filter_map(|f| {
                let value = p.get(f)?.as_str().filter(|v| !v.is_empty())?;
                Some((f.to_string(), value.into()))
            })
            .collect();
        let call = json!({ "toolCallId": item, "title": title, "kind": kind, "rawInput": input });
        let ask = Ask::Harness {
            request: request.clone(),
        };
        self.ask(thread, call, "Allow for this session", ask, out);
        true
    }

    fn ask(&mut self, thread: &str, mut call: Value, always: &str, ask: Ask, out: &mut Out) {
        self.next += 1;
        let id = format!("codex-approval-{}", self.next);
        if call.get("toolCallId").is_none() {
            call["toolCallId"] = id.clone().into();
        }
        call["status"] = "pending".into();
        let params = json!({
            "sessionId": thread,
            "toolCall": call,
            "options": [
                { "optionId": "allow_once", "name": "Allow once", "kind": "allow_once" },
                { "optionId": "allow_always", "name": always, "kind": "allow_always" },
                { "optionId": "reject", "name": "Reject", "kind": "reject_once" },
            ],
        });
        let id = raw(&id);
        self.asks.insert(id_key(&id), ask);
        out.client
            .push(Msg::request(id, "session/request_permission", raw(&params)));
    }

    /// Gives codex the user's choice. Anything but a clear yes is a no.
    fn answered(&mut self, ask: Ask, msg: Msg, out: &mut Out) {
        let result: Value = msg
            .outcome()
            .ok()
            .and_then(|r| decode(Some(&r)))
            .unwrap_or_default();
        let choice = match text(&result, "/outcome/outcome") {
            "selected" => text(&result, "/outcome/optionId"),
            _ => "",
        };
        match ask {
            Ask::Questions { request, keys } => {
                let mut answers = json!({});
                if result["action"] == "accept" {
                    for (index, key) in keys.into_iter().enumerate() {
                        let name = format!("question_{index}");
                        let given: Vec<_> = [name.clone(), format!("{name}_custom")]
                            .iter()
                            .filter_map(|name| result["content"][name].as_str())
                            .collect();
                        if !given.is_empty() {
                            answers[key] = json!({ "answers": given });
                        }
                    }
                }
                out.answer_codex(request, json!({"answers":answers}));
            }
            Ask::Tool { request, tool } => {
                if choice == "allow_always" {
                    self.always.insert(tool);
                }
                let action = match choice {
                    "allow_once" | "allow_always" => "accept",
                    _ => "decline",
                };
                out.answer_codex(request, elicited(action));
            }
            Ask::Harness { request } => {
                let decision = match choice {
                    "allow_once" => "accept",
                    "allow_always" => "acceptForSession",
                    _ => "decline",
                };
                out.answer_codex(request, json!({ "decision": decision }));
            }
        }
    }

    fn setup(&mut self, thread: &str, v: &Value, out: &mut Out) {
        if thread.is_empty() || text(v, "/model").is_empty() {
            return;
        }
        let commands = json!([
            {"name":"compact","description":"Compress context"},
            {"name":"review","description":"Review changes","input":{"hint":"[branch NAME | commit SHA | instructions]"}},
            {"name":"skills","description":"List or run skills","input":{"hint":"[name] [task]"}},
            {"name":"mcp","description":"List MCP tools"},
            {"name":"init","description":"Prepare AGENTS.md"},
            {"name":"plan","description":"Plan mode","input":{"hint":"[task | off]"}}
        ]);
        out.update(
            thread,
            json!({"sessionUpdate":"available_commands_update","availableCommands":commands}),
        );
        self.settings.insert(
            thread.into(),
            Settings {
                model: text(v, "/model").into(),
                effort: v["reasoningEffort"].clone(),
                plan: text(v, "/collaborationMode/mode") == "plan",
                ..Default::default()
            },
        );
        self.call(out, "model/list", json!({}), Call::Models(thread.into()));
    }

    fn notification(&mut self, msg: &Msg, out: &mut Out) {
        let p = params(msg);
        let thread = text(&p, "/threadId");
        if thread.is_empty() {
            return;
        }
        if self.agents.has(thread) {
            let item = &p["item"];
            match msg.method.as_str() {
                "item/completed" if text(item, "/type") == "agentMessage" => {
                    out.updates(self.agents.said(thread, item));
                }
                "item/started" | "item/completed" => {
                    let done = msg.method == "item/completed";
                    out.updates(self.agents.item(thread, item, done, false));
                }
                "turn/completed" => {
                    let (status, why) = (text(&p, "/turn/status"), text(&p, "/turn/error/message"));
                    out.updates(self.agents.ended(thread, status, why));
                }
                // What it thinks, plans and uses is its own business.
                _ => {}
            }
            return;
        }
        let chunk = |kind: &str, body: &str| {
            let content = json!({ "type": "text", "text": body });
            json!({ "sessionUpdate": kind, "content": content })
        };
        let completed_message =
            msg.method == "item/completed" && text(&p, "/item/type") == "agentMessage";
        if completed_message || msg.method == "item/agentMessage/delta" {
            if let Some(body) = self
                .turns
                .get_mut(thread)
                .and_then(|turn| turn.message_chunk(&p, completed_message))
                .filter(|s| !s.is_empty())
            {
                out.update(thread, chunk("agent_message_chunk", body));
            }
            return;
        }
        match msg.method.as_str() {
            "item/reasoning/summaryTextDelta" | "item/reasoning/textDelta" => {
                out.update(thread, chunk("agent_thought_chunk", text(&p, "/delta")));
            }
            "item/started" | "item/completed" => {
                let done = msg.method == "item/completed";
                if done
                    && text(&p, "/item/type") == "exitedReviewMode"
                    && self.turns.contains_key(thread)
                {
                    out.update(
                        thread,
                        chunk("agent_message_chunk", text(&p, "/item/review")),
                    );
                }
                out.updates(self.agents.item(thread, &p["item"], done, false));
            }
            "turn/started" => {
                if let Some(t) = self.turns.get_mut(thread)
                    && t.id.is_empty()
                {
                    t.id = text(&p, "/turn/id").into();
                    if t.cancel {
                        self.cancel(thread, out);
                    }
                }
            }
            "thread/tokenUsage/updated" => {
                if let (Some(used), Some(size)) = (
                    p["tokenUsage"]["last"]["totalTokens"].as_u64(),
                    p["tokenUsage"]["modelContextWindow"].as_u64(),
                ) && size > 0
                {
                    out.update(
                        thread,
                        json!({"sessionUpdate":"usage_update","used":used,"size":size}),
                    );
                }
            }
            "turn/plan/updated" => {
                let steps = p.get("plan").and_then(Value::as_array);
                let entries: Vec<_> = steps.into_iter().flatten().map(plan_entry).collect();
                out.update(
                    thread,
                    json!({ "sessionUpdate": "plan", "entries": entries }),
                );
            }
            "turn/completed" => {
                let turn = text(&p, "/turn/id");
                if self
                    .turns
                    .get(thread)
                    .is_none_or(|t| !t.id.is_empty() && t.id != turn)
                {
                    return;
                }
                let Some(ended) = self.turns.remove(thread) else {
                    return;
                };
                match text(&p, "/turn/status") {
                    "interrupted" => out.reply(ended.prompt, json!({ "stopReason": "cancelled" })),
                    "failed" => {
                        let why = match text(&p, "/turn/error/message") {
                            "" => "codex turn failed",
                            why => why,
                        };
                        out.fail(ended.prompt, RpcError::new(INTERNAL, why));
                    }
                    _ => out.reply(ended.prompt, json!({ "stopReason": "end_turn" })),
                }
            }
            _ => {}
        }
    }
}

/// app-server leaves out the `jsonrpc` member that ACP requires; everything
/// else is checked as usual.
fn parse(line: &[u8]) -> Result<Msg, String> {
    let mut object: crate::jsonrpc::Object =
        serde_json::from_slice(line).map_err(|e| e.to_string())?;
    object
        .entry("jsonrpc".into())
        .or_insert_with(|| raw(&"2.0"));
    Msg::parse(&crate::jsonrpc::encode(&object))
}

/// The folder of a thread. The sandbox stays the one the user set for codex.
fn thread_folder(p: &Value) -> Result<Value, RpcError> {
    let cwd = text(p, "/cwd");
    if Path::new(cwd).is_absolute() {
        Ok(json!({ "cwd": cwd }))
    } else {
        Err(RpcError::new(
            INVALID_PARAMS,
            "cwd must be an absolute path",
        ))
    }
}

fn elicited(action: &str) -> Value {
    json!({ "action": action, "content": null })
}

/// Turns down what is never offered to codex.
fn refusal(id: Raw, method: &str) -> Msg {
    let result = match method {
        "item/commandExecution/requestApproval" | "item/fileChange/requestApproval" => {
            json!({ "decision": "decline" })
        }
        "applyPatchApproval" | "execCommandApproval" => json!({ "decision": "denied" }),
        "mcpServer/elicitation/request" => elicited("decline"),
        _ => {
            let why = format!("sub2agent: {method} is not available");
            return Msg::answer(id, Err(RpcError::new(METHOD_NOT_FOUND, why)));
        }
    };
    Msg::answer(id, Ok(raw(&result)))
}

/// ACP content blocks as app-server input: all text as one item, then images.
fn codex_input(blocks: Option<&Vec<Value>>) -> Vec<Value> {
    let mut words = String::new();
    let mut images = Vec::new();
    for block in blocks.into_iter().flatten() {
        match text(block, "/type") {
            "text" => words.push_str(text(block, "/text")),
            "resource_link" => words.push_str(&format!("\n@{}\n", text(block, "/uri"))),
            "resource" => {
                let uri = text(block, "/resource/uri");
                match text(block, "/resource/text") {
                    "" => words.push_str(&format!("\n@{uri}\n")),
                    body => {
                        words.push_str(&format!("\n<context uri={uri:?}>\n{body}\n</context>\n"))
                    }
                }
            }
            "image" => {
                let (mime, data) = (text(block, "/mimeType"), text(block, "/data"));
                if mime.starts_with("image/") && !data.is_empty() {
                    let url = format!("data:{mime};base64,{data}");
                    images.push(json!({ "type": "image", "url": url }));
                }
            }
            _ => {}
        }
    }
    let words = (!words.trim().is_empty())
        .then(|| json!({ "type": "text", "text": words, "text_elements": [] }));
    words.into_iter().chain(images).collect()
}

fn plan_entry(step: &Value) -> Value {
    let status = match text(step, "/status") {
        "inProgress" | "in_progress" => "in_progress",
        "completed" => "completed",
        _ => "pending",
    };
    json!({ "content": text(step, "/step"), "priority": "medium", "status": status })
}

fn tool_kind(name: &str) -> &'static str {
    let name = name.to_lowercase();
    let has = |words: &[&str]| words.iter().any(|w| name.contains(w));
    if has(&["read"]) || name == "bashoutput" {
        "read"
    } else if has(&["edit", "write", "patch"]) {
        "edit"
    } else if has(&["exec"]) || name == "bash" || name == "powershell" {
        "execute"
    } else if has(&["grep", "glob", "list", "search"]) {
        "search"
    } else if has(&["fetch"]) {
        "fetch"
    } else {
        "other"
    }
}

#[cfg(test)]
#[path = "codex_tests.rs"]
mod tests;

fn chunk(kind: &str, body: &str) -> Value {
    json!({"sessionUpdate":kind,"content":{"type":"text","text":body}})
}
const INIT: &str = concat!(
    "Inspect this project and create AGENTS.md with development, build and test instructions. ",
    "If it exists, propose changes and wait for confirmation before editing."
);
fn review_target(args: &str) -> Value {
    if args.is_empty() {
        json!({"type":"uncommittedChanges"})
    } else if let Some(branch) = args.strip_prefix("branch ") {
        json!({"type":"baseBranch","branch":branch})
    } else if let Some(sha) = args.strip_prefix("commit ") {
        json!({"type":"commit","sha":sha})
    } else {
        json!({"type":"custom","instructions":args})
    }
}

#[derive(Default)]
struct Settings {
    model: String,
    effort: Value,
    plan: bool,
    models: Vec<Value>,
    skills: HashMap<String, String>,
}
impl Settings {
    fn options(&self) -> Vec<Value> {
        let mut options = vec![];
        let mut models = vec![];
        for m in &self.models {
            let id = text(m, "/model");
            if id.is_empty() {
                continue;
            }
            models.push(json!({"value":id,"name":m["displayName"]}));
            if id == self.model {
                let levels = m["supportedReasoningEfforts"]
                    .as_array()
                    .into_iter()
                    .flatten()
                    .map(|e| json!({"value":e["reasoningEffort"],"name":e["reasoningEffort"]}))
                    .collect::<Vec<_>>();
                if !levels.is_empty() {
                    let current = if self.effort.is_null() {
                        &m["defaultReasoningEffort"]
                    } else {
                        &self.effort
                    };
                    options.push(json!({"type":"select","id":"effort","category":"thought_level","name":"Effort","currentValue":current,"options":levels}));
                }
            }
        }
        if !models.is_empty() {
            options.insert(0,json!({"type":"select","id":"model","category":"model","name":"Model","currentValue":self.model,"options":models}));
        }
        options.push(json!({"type":"select","id":"mode","category":"mode","name":"Mode","currentValue":if self.plan{"plan"}else{"default"},"options":[{"value":"default","name":"Default"},{"value":"plan","name":"Plan"}]}));
        options
    }
    fn change(&mut self, key: &str, val: &str) -> bool {
        if !self.options().iter().any(|o| {
            o["id"] == key
                && o["options"]
                    .as_array()
                    .is_some_and(|vs| vs.iter().any(|v| v["value"] == val))
        }) {
            return false;
        }
        match key {
            "model" => {
                self.model = val.into();
                self.effort = Value::Null;
            }
            "mode" => self.plan = val == "plan",
            "effort" => self.effort = val.into(),
            _ => return false,
        }
        true
    }
}
