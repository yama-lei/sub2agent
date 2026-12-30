//! Ports of internal/acp/codex_test.go, for the Local mode the client runs.

use serde_json::{Value, json};

use super::*;

#[derive(Default)]
struct Rig {
    bridge: Option<CodexBridge>,
    to_agent: Vec<Value>,
    to_client: Vec<Value>,
}

fn value(msg: &Msg) -> Value {
    serde_json::from_slice(&msg.encode()).unwrap()
}

impl Rig {
    fn new() -> Self {
        Self {
            bridge: Some(CodexBridge::new("1")),
            ..Self::default()
        }
    }

    fn take(&mut self, out: Out) {
        self.to_agent.extend(out.agent.iter().map(value));
        self.to_client.extend(out.client.iter().map(value));
    }

    fn client(&mut self, line: Value) {
        let msg = Msg::parse(line.to_string().as_bytes()).unwrap();
        let out = self.bridge.as_mut().unwrap().from_client(msg);
        self.take(out);
    }

    fn agent(&mut self, line: Value) {
        let out = self
            .bridge
            .as_mut()
            .unwrap()
            .from_agent(line.to_string().as_bytes())
            .unwrap();
        self.take(out);
    }

    fn last_agent(&self) -> Value {
        self.to_agent
            .last()
            .expect("nothing sent to app-server")
            .clone()
    }

    fn last_client(&self) -> Value {
        self.to_client
            .last()
            .expect("nothing sent to the editor")
            .clone()
    }

    fn answer(&mut self, request: &Value, result: Value) {
        self.agent(json!({ "jsonrpc": "2.0", "id": request["id"], "result": result }));
    }

    fn choose(&mut self, ask: &Value, outcome: Value) {
        self.client(json!({ "jsonrpc": "2.0", "id": ask["id"], "result": { "outcome": outcome } }));
    }
}

fn prompt(id: u64, text: &str) -> Value {
    json!({ "jsonrpc": "2.0", "id": id, "method": "session/prompt",
        "params": { "sessionId": "th1", "prompt": [{ "type": "text", "text": text }] } })
}

#[test]
fn codex_bridge_prompt_round_trip() {
    let mut r = Rig::new();
    r.client(json!({ "jsonrpc": "2.0", "id": 0, "method": "initialize", "params": { "protocolVersion": 1 } }));
    let init = r.last_agent();
    r.answer(&init, json!({ "userAgent": "codex" }));
    assert_eq!(r.last_agent()["method"], "initialized");
    assert_eq!(
        r.last_client()["result"]["agentCapabilities"]["loadSession"],
        true
    );

    let cwd = tempfile::tempdir().unwrap();
    r.client(json!({ "jsonrpc": "2.0", "id": 1, "method": "session/new", "params": { "cwd": cwd.path(), "mcpServers": [] } }));
    let start = r.last_agent();
    assert_eq!(start["method"], "thread/start");
    r.answer(&start, json!({ "thread": { "id": "th1" } }));
    assert_eq!(r.last_client()["result"]["sessionId"], "th1");

    r.client(prompt(2, "hi"));
    let turn = r.last_agent();
    assert_eq!(turn["method"], "turn/start");
    assert_eq!(turn["params"]["input"][0]["text"], "hi");
    // A second prompt while one runs is refused.
    r.client(prompt(3, "again"));
    assert_eq!(r.last_client()["id"], 3);
    assert!(r.last_client()["error"].is_object());
    r.answer(&turn, json!({ "turn": { "id": "tu1" } }));
    r.agent(
        json!({ "jsonrpc": "2.0", "method": "item/agentMessage/delta",
        "params": { "threadId": "th1", "turnId": "tu1", "itemId": "i", "delta": "PONG" } }),
    );
    let update = r.last_client();
    assert_eq!(
        update["params"]["update"]["sessionUpdate"],
        "agent_message_chunk"
    );
    assert_eq!(update["params"]["update"]["content"]["text"], "PONG");
    r.agent(json!({ "jsonrpc": "2.0", "method": "turn/completed",
        "params": { "threadId": "th1", "turn": { "id": "tu1", "status": "completed" } } }));
    assert_eq!(r.last_client()["id"], 2);
    assert_eq!(r.last_client()["result"]["stopReason"], "end_turn");
}

#[test]
fn codex_bridge_cancel_before_turn_id_is_known() {
    let mut r = Rig::new();
    r.client(prompt(2, "hi"));
    let turn = r.last_agent();
    r.client(
        json!({ "jsonrpc": "2.0", "method": "session/cancel", "params": { "sessionId": "th1" } }),
    );
    assert_eq!(
        r.last_agent(),
        turn,
        "interrupt sent before the turn id was known"
    );
    r.answer(&turn, json!({ "turn": { "id": "tu9" } }));
    let interrupt = r.last_agent();
    assert_eq!(interrupt["method"], "turn/interrupt");
    assert_eq!(interrupt["params"]["turnId"], "tu9");
    r.agent(json!({ "jsonrpc": "2.0", "method": "turn/completed",
        "params": { "threadId": "th1", "turn": { "id": "tu9", "status": "interrupted" } } }));
    assert_eq!(r.last_client()["result"]["stopReason"], "cancelled");
}

#[test]
fn codex_app_server_requests_are_declined() {
    let mut r = Rig::new();
    for (method, want) in [
        ("item/commandExecution/requestApproval", Some("decline")),
        ("item/fileChange/requestApproval", Some("decline")),
        ("execCommandApproval", Some("denied")),
        ("applyPatchApproval", Some("denied")),
        ("mcpServer/elicitation/request", Some("decline")),
        ("account/chatgptAuthTokens/refresh", None),
    ] {
        r.agent(json!({ "jsonrpc": "2.0", "id": 50, "method": method, "params": {} }));
        let answer = r.last_agent();
        match want {
            None => assert!(answer["error"].is_object(), "{method}: {answer}"),
            Some(want) => assert!(
                answer["result"].to_string().contains(want),
                "{method}: {answer}"
            ),
        }
    }
    assert!(
        r.to_client.is_empty(),
        "app-server requests reached the editor"
    );
}

/// codex app-server speaks JSON-RPC without the "jsonrpc" member; found live
/// against codex-cli 0.174.0, where initialize was never answered.
#[test]
fn codex_app_server_replies_without_jsonrpc_field() {
    let mut r = Rig::new();
    r.client(json!({ "jsonrpc": "2.0", "id": 0, "method": "initialize", "params": { "protocolVersion": 1 } }));
    let id = r.last_agent()["id"].clone();
    r.agent(json!({ "id": id, "result": { "userAgent": "codex" } }));
    assert_eq!(r.to_client.len(), 1);
    assert!(r.last_client()["result"].is_object());
    r.agent(json!({ "id": 51, "method": "item/fileChange/requestApproval", "params": {} }));
    assert_eq!(r.last_agent()["result"]["decision"], "decline");
}

fn remote_approval(id: u64, thread: &str, tool: &str) -> Value {
    json!({ "id": id, "method": "mcpServer/elicitation/request", "params": {
        "threadId": thread, "turnId": "u1", "serverName": "remote", "mode": "form",
        "_meta": { "codex_approval_kind": "mcp_tool_call", "tool_name": tool, "tool_params": { "cmd": "echo hi" } },
        "message": format!("Allow the remote MCP server to run tool {tool:?}?"),
        "requestedSchema": { "type": "object", "properties": {} },
    } })
}

#[test]
fn codex_remote_tool_approval_asks_the_editor() {
    for (option, want) in [("allow_once", "accept"), ("reject", "decline")] {
        let mut r = Rig::new();
        r.agent(remote_approval(50, "th1", "exec_command"));
        let ask = r.last_client();
        assert_eq!(ask["method"], "session/request_permission");
        let p = &ask["params"];
        assert_eq!(p["sessionId"], "th1");
        assert!(
            p["toolCall"]["title"]
                .as_str()
                .unwrap()
                .contains("exec_command")
        );
        assert_eq!(p["toolCall"]["kind"], "execute");
        assert_eq!(p["toolCall"]["rawInput"]["cmd"], "echo hi");
        assert_eq!(p["options"].as_array().unwrap().len(), 3);
        assert!(
            r.to_agent.is_empty(),
            "answered app-server before the editor did"
        );
        r.choose(&ask, json!({ "outcome": "selected", "optionId": option }));
        let answer = r.last_agent();
        assert_eq!(answer["id"], 50);
        assert_eq!(answer["result"]["action"], want, "{option}");
    }
}

#[test]
fn codex_remote_tool_allow_always_is_per_thread_and_tool() {
    let mut r = Rig::new();
    r.agent(remote_approval(50, "th1", "exec_command"));
    let ask = r.last_client();
    r.choose(
        &ask,
        json!({ "outcome": "selected", "optionId": "allow_always" }),
    );
    let asked = r.to_client.len();
    r.agent(remote_approval(51, "th1", "exec_command"));
    assert_eq!(
        r.to_client.len(),
        asked,
        "an always-allowed tool was asked for again"
    );
    assert_eq!(r.last_agent()["result"]["action"], "accept");
    r.agent(remote_approval(52, "th1", "apply_patch"));
    r.agent(remote_approval(53, "th2", "exec_command"));
    assert_eq!(
        r.to_client.len(),
        asked + 2,
        "another tool or thread was not asked for"
    );
}

/// A cancelled or unparsable editor answer, and an elicitation that is not a
/// remote tool approval, are declined.
#[test]
fn codex_other_elicitations_are_declined() {
    let mut r = Rig::new();
    r.agent(remote_approval(50, "th1", "exec_command"));
    let ask = r.last_client();
    r.choose(&ask, json!({ "outcome": "cancelled" }));
    assert_eq!(r.last_agent()["result"]["action"], "decline");
    for request in [
        json!({ "id": 60, "method": "mcpServer/elicitation/request", "params": { "threadId": "th1", "serverName": "other",
            "_meta": { "codex_approval_kind": "mcp_tool_call", "tool_name": "x" } } }),
        json!({ "id": 61, "method": "mcpServer/elicitation/request", "params": { "threadId": "th1", "serverName": "remote", "message": "your password?" } }),
    ] {
        let n = r.to_client.len();
        r.agent(request.clone());
        assert_eq!(r.to_client.len(), n, "{request}");
        assert_eq!(r.last_agent()["result"]["action"], "decline", "{request}");
    }
}

/// The user's own codex places threads in the session's cwd and keeps their
/// sandbox settings.
#[test]
fn local_codex_thread_uses_session_cwd() {
    let mut r = Rig::new();
    let project = tempfile::tempdir().unwrap();
    let cwd = project.path();
    r.client(json!({ "jsonrpc": "2.0", "id": 1, "method": "session/new", "params": { "cwd": cwd, "mcpServers": [] } }));
    let start = r.last_agent();
    assert_eq!(start["method"], "thread/start");
    assert_eq!(start["params"], json!({ "cwd": cwd }));
    r.client(json!({ "jsonrpc": "2.0", "id": 2, "method": "session/load", "params": { "sessionId": "th1", "cwd": cwd, "mcpServers": [] } }));
    let resume = r.last_agent();
    assert_eq!(resume["method"], "thread/resume");
    assert_eq!(resume["params"], json!({ "cwd": cwd, "threadId": "th1" }));
    r.client(json!({ "jsonrpc": "2.0", "id": 3, "method": "session/new", "params": { "cwd": "rel", "mcpServers": [] } }));
    assert_eq!(r.last_client()["error"]["code"], INVALID_PARAMS);
}

/// Codex's own command and file approvals reach the editor and its choice
/// goes back as codex's decision.
#[test]
fn local_codex_harness_approval_asks_the_editor() {
    for (method, option, want) in [
        (
            "item/commandExecution/requestApproval",
            "allow_once",
            "accept",
        ),
        (
            "item/commandExecution/requestApproval",
            "allow_always",
            "acceptForSession",
        ),
        ("item/fileChange/requestApproval", "reject", "decline"),
    ] {
        let mut r = Rig::new();
        r.agent(
            json!({ "jsonrpc": "2.0", "id": 60, "method": method, "params": {
            "threadId": "th1", "turnId": "tu1", "itemId": "it9", "startedAtMs": 1,
            "command": "make test", "cwd": "/p", "reason": null } }),
        );
        let ask = r.last_client();
        assert_eq!(ask["method"], "session/request_permission");
        assert_eq!(ask["params"]["toolCall"]["toolCallId"], "it9");
        assert_eq!(ask["params"]["sessionId"], "th1");
        assert!(
            r.to_agent.is_empty(),
            "answered codex before the editor did"
        );
        r.choose(&ask, json!({ "outcome": "selected", "optionId": option }));
        let answer = r.last_agent();
        assert_eq!(answer["id"], 60);
        assert_eq!(answer["result"]["decision"], want, "{method} {option}");
    }
    let mut r = Rig::new();
    r.agent(
        json!({ "jsonrpc": "2.0", "id": 61, "method": "item/fileChange/requestApproval",
        "params": { "threadId": "th1", "turnId": "tu1", "itemId": "it1", "startedAtMs": 1 } }),
    );
    let ask = r.last_client();
    r.choose(&ask, json!({ "outcome": "cancelled" }));
    assert_eq!(r.last_agent()["result"]["decision"], "decline");
}

/// An answer to an ask that was never made, and a turn/start reply after the
/// turn ended, change nothing.
#[test]
fn codex_late_replies_are_dropped() {
    let mut r = Rig::new();
    r.client(json!({ "jsonrpc": "2.0", "id": "codex-approval-9", "result": { "outcome": { "outcome": "selected", "optionId": "allow_once" } } }));
    assert!(r.to_agent.is_empty());
    r.client(prompt(2, "hi"));
    let turn = r.last_agent();
    r.agent(json!({ "jsonrpc": "2.0", "method": "turn/completed",
        "params": { "threadId": "th1", "turn": { "id": "tu1", "status": "failed", "error": { "message": "boom" } } } }));
    assert_eq!(r.last_client()["error"]["message"], "boom");
    let n = r.to_client.len();
    r.agent(
        json!({ "jsonrpc": "2.0", "id": turn["id"], "error": { "code": -1, "message": "late" } }),
    );
    assert_eq!(
        r.to_client.len(),
        n,
        "a late turn/start error answered the prompt twice"
    );
}

#[test]
fn codex_final_message_without_deltas_is_emitted_once() {
    let mut r = Rig::new();
    r.client(prompt(1, "hi"));
    r.answer(&r.last_agent(), json!({"turn":{"id":"t1"}}));
    let delta = |item: &str, part: &str| {
        json!({ "method": "item/agentMessage/delta",
            "params": { "threadId": "th1", "turnId": "t1", "itemId": item, "delta": part } })
    };
    let item = |method: &str, turn: &str, id: &str, body: &str| {
        json!({ "method": method, "params": { "threadId": "th1", "turnId": turn,
            "item": { "type": "agentMessage", "id": id, "text": body } } })
    };
    r.agent(delta("a", "你"));
    r.agent(item("item/completed", "old", "b", "stale"));
    r.agent(item("item/started", "t1", "b", "done"));
    r.agent(item("item/completed", "t1", "a", "你好"));
    r.agent(item("item/completed", "t1", "b", "done"));
    r.agent(item("item/completed", "t1", "b", "done"));
    r.agent(delta("b", "late"));
    r.agent(delta("c", "!"));
    r.agent(item("item/completed", "t1", "c", "!"));
    r.agent(delta("d", "x"));
    r.agent(item("item/completed", "t1", "d", "different"));
    let chunks: Vec<_> = r
        .to_client
        .iter()
        .map(|msg| msg["params"]["update"]["content"]["text"].as_str().unwrap())
        .collect();
    assert_eq!(chunks, ["你", "好", "done", "!", "x"]);
}

#[test]
fn compact_is_not_sent_as_a_model_prompt() {
    let mut r = Rig::new();
    r.client(prompt(1, "/compact"));
    assert_eq!(r.last_agent()["method"], "thread/compact/start");
}
#[test]
fn resumed_thread_replays_assistant_response() {
    let mut r = Rig::new();
    r.client(json!({"jsonrpc":"2.0","id":1,"method":"session/load","params":{"sessionId":"th1","cwd":std::env::temp_dir()}}));
    r.answer(&r.last_agent(),json!({"thread":{"id":"th1","turns":[{"items":[{"type":"agentMessage","text":"yesterday"}]}]}}));
    assert!(
        r.to_client
            .iter()
            .any(|v| v["params"]["update"]["content"]["text"] == "yesterday")
    );
}

#[test]
fn commands_follow_new_session_id() {
    let mut r = Rig::new();
    r.client(json!({"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":std::env::temp_dir()}}));
    r.answer(
        &r.last_agent(),
        json!({"thread":{"id":"th1"},"model":"test"}),
    );
    assert_eq!(r.to_client[0]["result"]["sessionId"], "th1");
    assert_eq!(
        r.to_client[1]["params"]["update"]["sessionUpdate"],
        "available_commands_update"
    );
}

#[test]
fn review_completion_shows_native_findings() {
    let mut r = Rig::new();
    r.client(prompt(1, "/review branch main"));
    assert_eq!(
        r.last_agent()["params"]["target"],
        json!({"type":"baseBranch","branch":"main"})
    );
    r.agent(json!({"method":"item/completed","params":{"threadId":"th1","turnId":"rev","item":{"type":"exitedReviewMode","id":"item","review":"findings"}}}));
    assert!(
        r.to_client
            .iter()
            .any(|v| v["params"]["update"]["content"]["text"] == "findings")
    );
}

#[test]
fn codex_plan_accepts_question_and_records_context_usage() {
    let mut r = Rig::new();
    r.client(json!({"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":std::env::temp_dir()}}));
    r.answer(
        &r.last_agent(),
        json!({"thread":{"id":"th1"},"model":"one"}),
    );
    r.answer(&r.last_agent(),json!({"data":[{"model":"one","displayName":"One","defaultReasoningEffort":"high","supportedReasoningEfforts":[{"reasoningEffort":"high"}]}]}));
    r.client(prompt(2, "/plan inspect"));
    assert_eq!(
        r.last_agent()["params"]["collaborationMode"]["mode"],
        "plan"
    );
    r.agent(json!({"id":42,"method":"item/tool/requestUserInput","params":{"threadId":"th1","questions":[{"id":"test","question":"Pick","header":"Example"}]}}));
    let ask = r.last_client();
    assert_eq!(ask["method"], "elicitation/create");
    r.client(json!({"jsonrpc":"2.0","id":ask["id"],"result":{"action":"accept","content":{"question_0":"yes"}}}));
    assert_eq!(
        r.last_agent()["result"]["answers"]["test"]["answers"],
        json!(["yes"])
    );
    r.agent(json!({"method":"thread/tokenUsage/updated","params":{"threadId":"th1","tokenUsage":{"last":{"totalTokens":5},"modelContextWindow":10}}}));
    assert_eq!(r.last_client()["params"]["update"]["used"], 5);
}

/// The Go bridge plays the same file in internal/acp/codex_test.go.
#[test]
fn codex_items_are_shown_in_full() {
    let cases = include_str!("../../../../internal/acp/testdata/codex_items.json");
    let cases: Vec<Value> = serde_json::from_str(cases).unwrap();
    assert!(!cases.is_empty());
    for case in cases {
        let mut r = Rig::new();
        for message in case["codex"].as_array().unwrap() {
            r.agent(message.clone());
        }
        let want: Vec<_> = case["acp"].as_array().unwrap().iter().collect();
        let got: Vec<_> = r.to_client.iter().map(|m| &m["params"]["update"]).collect();
        assert_eq!(got, want, "{}", case["name"]);
        let known = |m: &Value| m["params"]["sessionId"] == "th1";
        assert!(r.to_client.iter().all(known), "{}", case["name"]);
    }
}

/// They asked in a session that the editor did not know.
#[test]
fn codex_agents_ask_in_the_session_of_the_user() {
    let mut r = Rig::new();
    r.agent(json!({"method":"item/completed","params":{"threadId":"th1","item":{
        "type":"collabAgentToolCall","id":"a","tool":"spawnAgent","status":"completed","receiverThreadIds":["kid"]}}}));
    r.agent(
        json!({"id":5,"method":"item/commandExecution/requestApproval","params":{
        "threadId":"kid","itemId":"c","command":"ls"}}),
    );
    let ask = r.last_client();
    assert_eq!(ask["params"]["sessionId"], "th1");
    r.choose(&ask, json!({"outcome":"selected","optionId":"allow_once"}));
    assert_eq!(r.last_agent()["result"]["decision"], "accept");
}

#[test]
fn codex_questions_keep_their_answers_and_descriptions() {
    let mut r = Rig::new();
    r.client(prompt(1, "x"));
    r.agent(json!({"id":5,"method":"item/tool/requestUserInput","params":{"threadId":"th1","questions":[
        {"id":"db","header":"Database","question":"Which?","isOther":true,"options":[{"label":"JSON","description":"One file"},{"label":"SQLite","description":""}]},
        {"id":"name","header":"Name","question":"What name?"},
        {"id":"os","header":"System","question":"Where?","options":[{"label":"Linux","description":""}]}]}}));
    let ask = r.last_client();
    let fields = &ask["params"]["requestedSchema"]["properties"];
    assert_eq!(fields["question_0"]["oneOf"][0]["description"], "One file");
    assert_eq!(fields["question_0_custom"]["type"], "string");
    assert_eq!(fields["question_1"]["description"], "What name?");
    assert!(fields["question_2_custom"].is_null());
    r.client(
        json!({"jsonrpc":"2.0","id":ask["id"],"result":{"action":"accept",
        "content":{"question_0_custom":"Redis","question_2":"Linux"}}}),
    );
    assert_eq!(
        r.last_agent()["result"],
        json!({"answers":{"db":{"answers":["Redis"]},"os":{"answers":["Linux"]}}})
    );
}

/// A command that the user had stopped came back as done. The Go bridge
/// plays the same file in internal/acp/codex_test.go.
#[test]
fn a_resumed_codex_thread_tells_what_was_stopped() {
    let cases = include_str!("../../../../internal/acp/testdata/codex_replay.json");
    let cases: Vec<Value> = serde_json::from_str(cases).unwrap();
    assert!(!cases.is_empty());
    for case in cases {
        let mut r = Rig::new();
        r.client(json!({"jsonrpc":"2.0","id":1,"method":"session/load","params":{"sessionId":"th1","cwd":std::env::temp_dir()}}));
        r.answer(
            &r.last_agent(),
            json!({"thread":{"id":"th1","turns":case["turns"]}}),
        );
        let want: Vec<_> = case["acp"].as_array().unwrap().iter().collect();
        let got = r.to_client.iter().map(|m| &m["params"]["update"]);
        let got: Vec<_> = got.take(want.len()).collect();
        assert_eq!(got, want, "{}", case["name"]);
    }
}

/// The approval said "Run /bin/bash -lc '…'" and the command once more, and
/// of a file change only that there was one.
#[test]
fn codex_approvals_name_the_command_and_the_file() {
    let mut r = Rig::new();
    r.agent(
        json!({"id":5,"method":"item/commandExecution/requestApproval","params":{
        "threadId":"th1","itemId":"c","command":"/bin/bash -lc 'rm -rf dist'","cwd":"/p"}}),
    );
    let call = r.last_client()["params"]["toolCall"].clone();
    assert_eq!(call["title"], "rm -rf dist");
    assert_eq!(
        call["rawInput"],
        json!({"command": "rm -rf dist", "cwd": "/p"})
    );
    // What is not plainly one command stays whole.
    r.agent(
        json!({"id":6,"method":"item/commandExecution/requestApproval","params":{
        "threadId":"th1","itemId":"d","command":"/bin/bash -lc \"echo $HOME\""}}),
    );
    let call = r.last_client()["params"]["toolCall"].clone();
    assert_eq!(call["title"], "/bin/bash -lc \"echo $HOME\"");

    let change = json!({"type":"fileChange","id":"f","status":"inProgress","changes":[
        {"path":"/p/calc.py","kind":{"type":"update"},"diff":"@@ -1 +1 @@\n-a\n+b\n"}]});
    r.agent(json!({"method":"item/started","params":{"threadId":"th1","item":change}}));
    let shown = r.last_client()["params"]["update"]["title"].clone();
    r.agent(
        json!({"id":7,"method":"item/fileChange/requestApproval","params":{
        "threadId":"th1","itemId":"f"}}),
    );
    let ask = r.last_client()["params"]["toolCall"]["title"].clone();
    assert!(ask.as_str().is_some_and(|t| t.contains("calc.py")), "{ask}");
    assert_eq!(ask, shown);
    let mut declined = change.clone();
    declined["status"] = "declined".into();
    r.agent(json!({"method":"item/completed","params":{"threadId":"th1","item":declined}}));
    let end = r.last_client()["params"]["update"].clone();
    assert_eq!(end["_meta"]["com.subagent/tool"]["rejected"], true);
}
