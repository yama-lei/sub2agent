//! A client and a server of different versions work together: nobody can
//! upgrade both at the same moment. `scripts/compat.sh` runs this with the
//! programs of the last release in `SUB_TEST_CLIENT` or `SUB_TEST_SERVER`;
//! without them, both sides are the current ones.
#![cfg(unix)]
#![allow(clippy::expect_used, clippy::unwrap_used)]

#[allow(dead_code)]
#[path = "../../remote/tests/remote/server.rs"]
mod server;

use std::ffi::OsString;
use std::io::{BufRead, BufReader, Write};
use std::process::{Child, ChildStdin, Command, Stdio};
use std::sync::mpsc::{Receiver, channel};
use std::time::Duration;

use serde_json::{Value, json};

const LIMIT: Duration = Duration::from_secs(20);

const AGENT: &str = r#"
import json, os, subprocess, sys

def send(o):
    print(json.dumps(dict(o, jsonrpc="2.0")), flush=True)

def say(text):
    send({"method":"session/update","params":{"sessionId":sid,"update":
        {"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":text}}}})

def rpc(method, params):
    print(json.dumps({"jsonrpc":"2.0","id":1,"method":method,"params":params}),
          file=shim.stdin, flush=True)
    return json.loads(shim.stdout.readline())["result"]

def tool(name, **args):
    return rpc("tools/call", {"name":name,"arguments":args})

sid = "conversation"
for line in sys.stdin:
    m = json.loads(line)
    method, mid = m.get("method"), m.get("id")
    if method == "initialize":
        send({"id":mid,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":True}}})
    elif method in ("session/new", "session/load"):
        run = [SERVER_BIN] + m["params"]["mcpServers"][0]["args"]
        if method == "session/load":
            sid = m["params"]["sessionId"]
            say("old history")
        send({"id":mid,"result":{"sessionId":sid} if method == "session/new" else {}})
    elif method == "session/prompt":
        shim = subprocess.Popen(run, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        rpc("initialize", {})
        say("read " + tool("Read", file_path="input.txt")["content"][0]["text"])
        outside = tool("Write", file_path="../outside.txt", content="refuse")
        assert outside.get("isError"), outside
        send({"id":"ask","method":"session/request_permission","params":{
            "sessionId":sid,"toolCall":{"toolCallId":"write","title":"Write output"},
            "options":[{"optionId":"yes","kind":"allow_once","name":"Yes"},
                       {"optionId":"no","kind":"reject_once","name":"No"}]}})
        answer = json.loads(sys.stdin.readline())
        assert answer["result"]["outcome"]["optionId"] == "yes", answer
        written = tool("Write", file_path="output.txt", content=m["params"]["prompt"][-1]["text"])
        assert not written.get("isError"), written
        shell = tool("Bash", command="cat output.txt")
        say("ran " + json.dumps(shell))
        shim.stdin.close()
        shim.wait()
        send({"id":mid,"result":{"stopReason":"end_turn"}})
"#;

fn client(server: &server::Server) -> Command {
    let program = std::env::var_os("SUB_TEST_CLIENT")
        .unwrap_or_else(|| OsString::from(env!("CARGO_BIN_EXE_sub-next")));
    let mut command = Command::new(program);
    command
        .env("HOME", server.path("home"))
        .env("XDG_RUNTIME_DIR", server.path("run"))
        .env("NO_PROXY", "*")
        .env_remove("SUB2AGENT_CONFIG")
        .env_remove("SUB2AGENT_SERVER")
        .env_remove("SUB2AGENT_TOKEN");
    command
}

/// An editor on `sub acp cloud:claude`, through the Local Host.
struct Editor {
    child: Child,
    input: ChildStdin,
    lines: Receiver<Value>,
    said: String,
    next: i64,
}

impl Editor {
    fn open(server: &server::Server) -> Self {
        let mut child = client(server)
            .args(["acp", "cloud:claude", "--config"])
            .arg(server.path("client/config.toml"))
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .spawn()
            .unwrap();
        let input = child.stdin.take().unwrap();
        let output = BufReader::new(child.stdout.take().unwrap());
        let (tx, lines) = channel();
        std::thread::spawn(move || {
            for line in output.lines().map_while(Result::ok) {
                if tx.send(serde_json::from_str(&line).unwrap()).is_err() {
                    return;
                }
            }
        });
        let mut editor = Self {
            child,
            input,
            lines,
            said: String::new(),
            next: 0,
        };
        editor.call(
            "initialize",
            &json!({"protocolVersion":1,"clientCapabilities":{}}),
        );
        editor
    }

    fn send(&mut self, message: &Value) {
        writeln!(self.input, "{message}").unwrap();
    }

    /// Answers every permission request with yes.
    fn call(&mut self, method: &str, params: &Value) -> Value {
        self.next += 1;
        let id = json!(self.next);
        self.send(&json!({"jsonrpc":"2.0","id":id,"method":method,"params":params}));
        loop {
            let message = self
                .lines
                .recv_timeout(LIMIT)
                .unwrap_or_else(|_| panic!("no answer to {method}; so far: {}", self.said));
            if message["method"] == "session/request_permission" {
                self.send(&json!({"jsonrpc":"2.0","id":message["id"],
                    "result":{"outcome":{"outcome":"selected","optionId":"yes"}}}));
            } else if message["id"] == id {
                assert!(message.get("error").is_none(), "{method}: {message}");
                return message["result"].clone();
            } else if let Some(text) = message["params"]["update"]["content"]["text"].as_str() {
                self.said += text;
            }
        }
    }

    fn close(mut self) {
        drop(self.input);
        self.child.wait().unwrap();
    }
}

#[test]
fn a_client_and_a_server_of_different_versions_work_together() {
    let agent = server::Agent {
        name: "claude",
        script: AGENT,
        acp: true,
    };
    let Some(server) = server::Server::start_config(&[agent], "8m", "2s", "none", "") else {
        return;
    };
    let config = server.path("client/config.toml");
    // Written by hand: `write_client` may know keys that a released client
    // does not.
    std::fs::create_dir_all(server.path("client")).unwrap();
    std::fs::create_dir_all(server.path("home")).unwrap();
    let mut text = format!("server = {:?}\ntoken = {:?}\n", server.url, server.key);
    // What this version added must not get in the way at an older server.
    let current = std::env::var_os("SUB_TEST_CLIENT").is_none();
    if current {
        text += "[transcript]\nsync = true\n";
    }
    std::fs::write(&config, text).unwrap();
    let cwd = server.path("project");
    std::fs::create_dir_all(&cwd).unwrap();
    std::fs::write(cwd.join("input.txt"), "visible").unwrap();

    if current {
        let account = client(&server)
            .args(["account", "--config"])
            .arg(&config)
            .output()
            .unwrap();
        assert!(account.status.success(), "{account:?}");
        let account: Value = serde_json::from_slice(&account.stdout).unwrap();
        assert!(account.to_string().contains("claude"), "{account}");
    }

    let mut editor = Editor::open(&server);
    let made = editor.call("session/new", &json!({"cwd":cwd,"mcpServers":[]}));
    let sid = made["sessionId"].clone();
    let prompt = |text: &str| json!({"sessionId":sid,"prompt":[{"type":"text","text":text}]});
    let done = editor.call("session/prompt", &prompt("first"));
    assert_eq!(done["stopReason"], "end_turn");
    assert!(editor.said.contains("visible"), "{}", editor.said);
    assert!(editor.said.contains("first"), "{}", editor.said);
    assert!(!server.path("outside.txt").exists());
    editor.call("session/close", &json!({"sessionId":sid}));
    editor.close();

    let mut editor = Editor::open(&server);
    editor.call(
        "session/load",
        &json!({"sessionId":sid,"cwd":cwd,"mcpServers":[]}),
    );
    assert!(!editor.said.is_empty(), "no history");
    editor.call("session/prompt", &prompt("second"));
    let written = std::fs::read_to_string(cwd.join("output.txt")).unwrap();
    assert_eq!(written, "second");
    editor.call("session/close", &json!({"sessionId":sid}));
    editor.close();

    let stopped = client(&server)
        .args(["host", "stop", "--config"])
        .arg(&config)
        .output()
        .unwrap();
    assert!(stopped.status.success(), "{stopped:?}");
}
