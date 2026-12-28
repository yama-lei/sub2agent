//! A stand-in for `opencode acp`, for tests of what Local Host adds to it:
//! ACP on stdio and, on a loopback port, the part of its HTTP API that is
//! used. It leaves out what opencode 1.19.6 leaves out: it drops commands it
//! does not know, and only its event stream tells what a subagent asks.

#![allow(clippy::expect_used, reason = "test harness: failures should panic")]

use std::collections::HashMap;
use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::sync::mpsc::{Sender, channel};
use std::sync::{Arc, Mutex};

use serde_json::{Value, json};

const ROOT: &str = "ses_root";
const CHILD: &str = "ses_child";

#[derive(Default)]
struct State {
    messages: Vec<Value>,
    reverted: Option<String>,
    streams: Vec<Sender<Value>>,
    /// Asks that wait for an HTTP answer.
    waiting: HashMap<String, Sender<Value>>,
}

type Shared = Arc<Mutex<State>>;

fn main() {
    let args: Vec<_> = std::env::args().collect();
    let after = |name: &str| {
        let at = args.iter().position(|a| a == name).expect(name);
        args[at + 1].clone()
    };
    assert_eq!(args[1], "acp");
    assert_eq!(after("--hostname"), "127.0.0.1");
    let user = std::env::var("OPENCODE_SERVER_USERNAME").expect("user");
    let password = std::env::var("OPENCODE_SERVER_PASSWORD").expect("password");
    let login = format!("Basic {}", base64(format!("{user}:{password}").as_bytes()));
    let port = after("--port");
    let listener = TcpListener::bind(format!("127.0.0.1:{port}")).expect("bind");
    let state = Shared::default();
    let shared = state.clone();
    std::thread::spawn(move || {
        for stream in listener.incoming().flatten() {
            let (state, login) = (shared.clone(), login.clone());
            std::thread::spawn(move || serve(stream, &state, &login));
        }
    });
    for line in std::io::stdin().lines() {
        let msg: Value = serde_json::from_str(&line.expect("line")).expect("JSON");
        let state = state.clone();
        std::thread::spawn(move || acp(&msg, &state));
    }
}

fn send(msg: &Value) {
    let mut out = std::io::stdout().lock();
    writeln!(out, "{msg}")
        .and_then(|()| out.flush())
        .expect("stdout");
}

fn update(update: &Value) {
    send(&json!({ "jsonrpc": "2.0", "method": "session/update",
        "params": { "sessionId": ROOT, "update": update } }));
}

fn say(text: &str) {
    update(
        &json!({ "sessionUpdate": "agent_message_chunk", "content": { "type": "text", "text": text } }),
    );
}

fn acp(msg: &Value, state: &Shared) {
    let result = match msg["method"].as_str().unwrap_or_default() {
        "initialize" => {
            json!({ "protocolVersion": 1, "agentCapabilities": { "loadSession": true } })
        }
        "session/new" => json!({ "sessionId": ROOT }),
        "session/prompt" => {
            prompt(&msg["params"]["prompt"], state);
            json!({ "stopReason": "end_turn" })
        }
        _ => return,
    };
    send(&json!({ "jsonrpc": "2.0", "id": msg["id"], "result": result }));
    if msg["method"] == "session/new" {
        update(&json!({ "sessionUpdate": "available_commands_update",
            "availableCommands": [{ "name": "review", "description": "Review changes" }] }));
    }
}

fn prompt(blocks: &Value, state: &Shared) {
    let blocks = blocks.as_array().expect("blocks");
    let text: String = blocks.iter().filter_map(|b| b["text"].as_str()).collect();
    if text.trim().starts_with('/') && !matches!(text.trim(), "/review" | "/compact") {
        return; // Dropped without a word.
    }
    let id = {
        let mut s = state.lock().expect("state");
        let id = format!("msg_{}", s.messages.len());
        s.messages
            .push(json!({ "info": { "id": id, "role": "user" },
            "parts": [{ "type": "text", "text": text }] }));
        s.reverted = None;
        id
    };
    match text.as_str() {
        "subagent" => {
            event(
                state,
                "session.created",
                json!({ "info": { "id": CHILD, "parentID": ROOT } }),
            );
            let answer = ask(
                state,
                "permission.asked",
                json!({ "id": "per_1", "sessionID": CHILD,
                "permission": "bash", "patterns": ["ls"], "metadata": { "command": "ls" } }),
            );
            say(&format!("permission:{answer}"));
        }
        "question" => {
            let answer = ask(
                state,
                "question.asked",
                json!({ "id": "que_1", "sessionID": ROOT,
                "questions": [{ "question": "Which?", "header": "H", "options": [
                    { "label": "A", "description": "a" }, { "label": "B", "description": "b" }] }] }),
            );
            say(&format!("question:{answer}"));
        }
        _ => say(&format!("{id}:{text}")),
    }
}

fn ask(state: &Shared, kind: &str, properties: Value) -> Value {
    let (tx, rx) = channel();
    let id = properties["id"].as_str().expect("id").to_string();
    state.lock().expect("state").waiting.insert(id, tx);
    event(state, kind, properties);
    rx.recv().expect("answer")
}

fn event(state: &Shared, kind: &str, properties: Value) {
    let event = json!({ "directory": "/", "payload": { "type": kind, "properties": properties } });
    // A real one starts a turn long after the Host listens.
    for _ in 0..500 {
        let streams = &state.lock().expect("state").streams;
        if !streams.is_empty() {
            for stream in streams {
                let _ = stream.send(event.clone());
            }
            return;
        }
        std::thread::sleep(std::time::Duration::from_millis(10));
    }
    panic!("nobody follows the events");
}

fn serve(mut stream: TcpStream, state: &Shared, login: &str) {
    let mut reader = BufReader::new(stream.try_clone().expect("clone"));
    let mut lines = Vec::new();
    loop {
        let mut line = String::new();
        reader.read_line(&mut line).expect("head");
        if line.trim_end().is_empty() {
            break;
        }
        lines.push(line.trim_end().to_string());
    }
    let header = |name: &str| {
        lines.iter().find_map(|line| {
            let (key, value) = line.split_once(": ")?;
            key.eq_ignore_ascii_case(name).then(|| value.to_string())
        })
    };
    let answer = |mut stream: &TcpStream, status: &str, body: &str| {
        let _ = write!(
            stream,
            "HTTP/1.1 {status}\r\nConnection: close\r\n\r\n{body}"
        );
    };
    if header("Authorization").as_deref() != Some(login) {
        return answer(&stream, "401 Unauthorized", "");
    }
    let length = header("Content-Length").map_or(0, |n| n.parse().expect("length"));
    let mut body = vec![0; length];
    reader.read_exact(&mut body).expect("body");
    let body: Value = serde_json::from_slice(&body).unwrap_or_default();
    let mut words = lines[0].split(' ');
    let (method, target) = (words.next().expect("method"), words.next().expect("path"));
    let (path, query) = target.split_once('?').unwrap_or((target, ""));
    if path == "/global/event" {
        let (tx, rx) = channel();
        state.lock().expect("state").streams.push(tx);
        let _ = write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n"
        );
        for event in rx {
            if write!(stream, "data: {event}\n\n").is_err() {
                return;
            }
        }
        return;
    }
    // An absolute path: `/...`, or `C:\...` on Windows.
    let folder = query.strip_prefix("directory=").unwrap_or_default();
    let absolute = if cfg!(windows) {
        folder.get(1..).is_some_and(|f| f.starts_with("%3A%5C"))
    } else {
        folder.starts_with("%2F")
    };
    assert!(absolute, "no folder: {target}");
    let mut s = state.lock().expect("state");
    let info = |s: &State| {
        let mut info = json!({ "id": ROOT, "title": "A title" });
        if let Some(id) = &s.reverted {
            info["revert"] = json!({ "messageID": id });
            info["summary"] = json!({ "files": 2 });
        }
        info.to_string()
    };
    let parts: Vec<_> = path.trim_start_matches('/').split('/').collect();
    let reply = match (method, parts.as_slice()) {
        ("GET", ["session", ROOT]) => info(&s),
        ("GET", ["session", ROOT, "message"]) => json!(s.messages).to_string(),
        ("POST", ["session", ROOT, "revert"]) => {
            s.reverted = body["messageID"].as_str().map(String::from);
            info(&s)
        }
        ("POST", ["session", ROOT, "unrevert"]) => {
            s.reverted = None;
            info(&s)
        }
        ("POST", ["permission" | "question", id, "reply"]) => {
            let waiting = s.waiting.remove(*id).expect("asked");
            waiting.send(body).expect("waiting");
            "true".into()
        }
        ("POST", ["question", id, "reject"]) => {
            let waiting = s.waiting.remove(*id).expect("asked");
            waiting.send("rejected".into()).expect("waiting");
            "true".into()
        }
        ("GET", ["mcp"]) => json!({ "docs": { "status": "connected" },
            "web": { "status": "failed", "error": "no route" } })
        .to_string(),
        _ => {
            let why = json!({ "name": "NotFound", "data": { "message": "no such thing" } });
            return answer(&stream, "404 Not Found", &why.to_string());
        }
    };
    answer(&stream, "200 OK", &reply);
}

fn base64(bytes: &[u8]) -> String {
    const DIGITS: &[u8] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    let mut out = String::new();
    for chunk in bytes.chunks(3) {
        let n = (0..3).fold(0, |n, i| n << 8 | usize::from(*chunk.get(i).unwrap_or(&0)));
        for i in 0..4 {
            out.push(if i <= chunk.len() {
                DIGITS[n >> (18 - 6 * i) & 63].into()
            } else {
                '='
            });
        }
    }
    out
}
