//! A cut connection in the middle of a turn (spec §13.16). The worker goes
//! back to the same agent, and nothing is lost, repeated or run twice.

use std::path::PathBuf;
use std::sync::atomic::Ordering;
use std::time::Duration;

use serde_json::{Value, json};
use sub_remote::acp::LOST_REQUEST;

use crate::acp::{Editor, initialize};
use crate::relay::Relay;
use crate::server::{Agent, Server};

/// A prompt is a list of words. "gate:x" waits for the file x; "tool" runs a
/// local command that takes until the file "done" exists; "ask" asks for
/// permission; "hang" waits for the cancel; others are said.
const AGENT: &str = r#"
import json, os, subprocess, sys, time
def send(o):
    print(json.dumps(dict(o, jsonrpc="2.0")), flush=True)
def recv():
    line = sys.stdin.readline()
    if not line: sys.exit(0)
    m = json.loads(line)
    with open(os.path.join(DIR, "log"), "a") as f:
        what = m.get("method") or "answer"
        if what == "session/prompt": what = "prompt " + m["params"]["prompt"][0]["text"]
        f.write(what + "\n")
    return m
def say(text):
    send({"method":"session/update","params":{"sessionId":"s1","update":
        {"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":text + "."}}}})
def tool():
    p = subprocess.Popen([SERVER_BIN] + args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    def rpc(i, method, params):
        print(json.dumps({"jsonrpc":"2.0","id":i,"method":method,"params":params}), file=p.stdin, flush=True)
        return json.loads(p.stdout.readline())["result"]
    rpc(1, "initialize", {})
    r = rpc(2, "tools/call", {"name":"Bash","arguments":{"command":
        "echo x >> runs; while [ ! -e done ]; do sleep 0.05; done; echo finished"}})
    p.stdin.close(); p.wait()
    return r["content"][0]["text"].strip()
while True:
    m = recv()
    method, mid = m.get("method"), m.get("id")
    if method == "initialize":
        send({"id":mid,"result":{"protocolVersion":1,"agentCapabilities":{}}})
    elif method == "session/new":
        args = m["params"]["mcpServers"][0]["args"]
        send({"id":mid,"result":{"sessionId":"s1"}})
    elif method == "session/prompt":
        why = "end_turn"
        for word in m["params"]["prompt"][0]["text"].split():
            if word.startswith("gate:"):
                while not os.path.exists(os.path.join(DIR, word[5:])): time.sleep(0.02)
            elif word == "tool":
                say(tool())
            elif word == "ask":
                send({"id":"p","method":"session/request_permission","params":{"sessionId":"s1","options":[]}})
                say(str(recv().get("result",{}).get("outcome",{}).get("optionId")))
            elif word == "hang":
                while recv().get("method") != "session/cancel": pass
                say("wound-down")
                why = "cancelled"
            else:
                say(word)
        send({"id":mid,"result":{"stopReason":why}})
"#;

struct Turn {
    server: Server,
    relay: Relay,
    editor: Editor,
    updates: Vec<Value>,
}

impl Turn {
    async fn open(offline_cancel: &str) -> Option<Self> {
        let agent = Agent {
            name: "claude",
            script: AGENT,
            acp: true,
        };
        let extra = format!("offline_cancel = {offline_cancel:?}");
        let server = Server::start_config(&[agent], "8m", "2s", "none", &extra)?;
        let relay = Relay::start(&server.address).await;
        let mut config = server.config();
        config.server = format!("ws://{}", relay.address);
        config.policy.shell = sub_wire::config::ShellPolicy::Allow;
        let mut editor = Editor::start(config, &server);
        let mut updates = Vec::new();
        editor.send(initialize(1)).await;
        editor.reply(1, &mut updates).await;
        editor
            .send(json!({"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/x","mcpServers":[]}}))
            .await;
        editor.reply(2, &mut updates).await;
        Some(Self {
            server,
            relay,
            editor,
            updates,
        })
    }

    async fn prompt(&mut self, id: i64, text: &str) {
        self.editor
            .send(json!({"jsonrpc":"2.0","id":id,"method":"session/prompt",
                "params":{"sessionId":"s1","prompt":[{"type":"text","text":text}]}}))
            .await;
    }

    async fn reply(&mut self, id: i64) -> Value {
        self.editor.reply(id, &mut self.updates).await
    }

    fn said(&self) -> String {
        let text = |u: &Value| {
            u["params"]["update"]["content"]["text"]
                .as_str()
                .unwrap_or_default()
                .to_string()
        };
        self.updates.iter().map(text).collect()
    }

    /// Reads updates until the agent has said `text`.
    async fn until(&mut self, text: &str) {
        while !self.said().contains(text) {
            let m = self.editor.next().await;
            assert_eq!(m["method"], "session/update", "{m}");
            self.updates.push(m);
        }
    }

    fn touch(&self, name: &str) {
        std::fs::write(self.server.path(name), "").unwrap();
    }

    fn local(&self, name: &str) -> PathBuf {
        self.server.options("claude").cwd.join(name)
    }

    fn log(&self) -> String {
        std::fs::read_to_string(self.server.path("log")).unwrap_or_default()
    }

    fn connections(&self) -> usize {
        self.relay.connections.load(Ordering::SeqCst)
    }

    async fn end(self) {
        assert_eq!(self.editor.end().await, Ok(()));
    }
}

async fn wait(what: &str, mut done: impl FnMut() -> bool) {
    for _ in 0..1000 {
        if done() {
            return;
        }
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
    panic!("waited too long for {what}");
}

#[tokio::test(flavor = "multi_thread")]
async fn output_written_during_a_cut_arrives_once() {
    let Some(mut t) = Turn::open("2m").await else {
        return;
    };
    t.prompt(3, "one gate:go two three").await;
    t.until("one.").await;
    t.relay.refuse(Duration::from_millis(700));
    t.relay.cut();
    t.touch("go");
    assert_eq!(t.reply(3).await["result"]["stopReason"], "end_turn");
    assert_eq!(t.said(), "one.two.three.");
    assert!(t.connections() > 1);
    assert_eq!(t.log().matches("prompt").count(), 1, "{}", t.log());
    t.end().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn a_tool_that_finishes_during_a_cut_runs_once_and_reports() {
    let Some(mut t) = Turn::open("2m").await else {
        return;
    };
    t.prompt(3, "tool").await;
    let runs = t.local("runs");
    wait("the tool", || runs.exists()).await;
    t.relay.refuse(Duration::from_millis(700));
    t.relay.cut();
    std::fs::write(t.local("done"), "").unwrap();
    assert_eq!(t.reply(3).await["result"]["stopReason"], "end_turn");
    assert!(t.said().contains("finished"), "{}", t.said());
    assert_eq!(std::fs::read_to_string(runs).unwrap(), "x\n");
    t.end().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn an_approval_given_while_offline_still_counts() {
    let Some(mut t) = Turn::open("2m").await else {
        return;
    };
    t.prompt(3, "ask").await;
    let ask = t.editor.next().await;
    assert_eq!(ask["method"], "session/request_permission", "{ask}");
    t.relay.refuse(Duration::from_millis(700));
    t.relay.cut();
    t.editor
        .send(json!({"jsonrpc":"2.0","id":ask["id"],"result":{"outcome":{"outcome":"selected","optionId":"yes"}}}))
        .await;
    assert_eq!(t.reply(3).await["result"]["stopReason"], "end_turn");
    assert_eq!(t.said(), "yes.");
    t.end().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn a_prompt_sent_while_offline_arrives_once() {
    let Some(mut t) = Turn::open("2m").await else {
        return;
    };
    t.relay.refuse(Duration::from_millis(700));
    t.relay.cut();
    tokio::time::sleep(Duration::from_millis(100)).await;
    t.prompt(3, "hello").await;
    assert_eq!(t.reply(3).await["result"]["stopReason"], "end_turn");
    assert_eq!(t.said(), "hello.");
    assert_eq!(t.log().matches("prompt").count(), 1, "{}", t.log());
    // And again: every cut starts over.
    t.relay.cut();
    t.prompt(4, "again").await;
    assert_eq!(t.reply(4).await["result"]["stopReason"], "end_turn");
    assert_eq!(t.said(), "hello.again.");
    t.end().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn a_stop_while_offline_stops_the_tool_at_once_and_comes_first() {
    let Some(mut t) = Turn::open("2m").await else {
        return;
    };
    t.prompt(3, "tool hang").await;
    let runs = t.local("runs");
    wait("the tool", || runs.exists()).await;
    t.relay.refuse(Duration::from_secs(1));
    t.relay.cut();
    tokio::time::sleep(Duration::from_millis(200)).await;
    t.editor
        .send(json!({"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s1"}}))
        .await;
    // Not for the agent before the cancel, though it is asked first.
    t.prompt(4, "next").await;
    assert_eq!(t.reply(3).await["result"]["stopReason"], "cancelled");
    assert!(t.said().contains("stopped by the user"), "{}", t.said());
    assert_eq!(t.reply(4).await["result"]["stopReason"], "end_turn");
    let log = t.log();
    let (cancel, next) = (log.find("session/cancel"), log.find("prompt next"));
    assert!(cancel.is_some() && cancel < next, "{log}");
    t.end().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn a_stopped_prompt_that_never_left_is_not_sent() {
    let Some(mut t) = Turn::open("2m").await else {
        return;
    };
    t.relay.refuse(Duration::from_secs(1));
    t.relay.cut();
    tokio::time::sleep(Duration::from_millis(200)).await;
    t.prompt(3, "never").await;
    tokio::time::sleep(Duration::from_millis(100)).await;
    t.editor
        .send(json!({"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s1"}}))
        .await;
    assert_eq!(t.reply(3).await["result"]["stopReason"], "cancelled");
    t.prompt(4, "later").await;
    assert_eq!(t.reply(4).await["result"]["stopReason"], "end_turn");
    assert!(!t.log().contains("never"), "{}", t.log());
    t.end().await;
}

/// Both ends give the turn up by themselves. The agent, which could not load
/// the conversation again, stays, and its last words arrive later.
#[tokio::test(flavor = "multi_thread")]
async fn a_long_cut_cancels_the_turn_and_its_rest_still_arrives() {
    let Some(mut t) = Turn::open("1s").await else {
        return;
    };
    t.prompt(3, "tool hang").await;
    let runs = t.local("runs");
    wait("the tool", || runs.exists()).await;
    t.relay.refuse(Duration::from_secs(3));
    t.relay.cut();
    let lost = t.reply(3).await;
    assert_eq!(lost["error"]["message"], LOST_REQUEST, "{lost}");
    wait("the cancel", || t.log().contains("session/cancel")).await;
    tokio::time::sleep(Duration::from_secs(2)).await;
    t.prompt(4, "next").await;
    // The late answer to 3 is not repeated: `reply` would skip it.
    loop {
        let m = t.editor.next().await;
        assert_ne!(m["id"], 3, "{m}");
        if m["id"] == 4 {
            assert_eq!(m["result"]["stopReason"], "end_turn", "{m}");
            break;
        }
        t.updates.push(m);
    }
    assert!(t.said().ends_with("wound-down.next."), "{}", t.said());
    assert_eq!(std::fs::read_to_string(runs).unwrap(), "x\n");
    t.end().await;
}
