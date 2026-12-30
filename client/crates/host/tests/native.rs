//! Conversations of the agents' own programs in the Host's list.

// clippy.toml allows these in test functions only, not in their helpers.
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod common;

use std::path::{Path, PathBuf};
use std::time::{Duration, SystemTime};

use common::*;
use serde_json::{Value, json};
use sub_host::NativeHomes;

const NATIVE: &str = "0b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a";

/// A Host whose Claude Code is the mock agent, and a home for its files.
fn host(f: &Fixture) -> (Running, PathBuf) {
    let mut cfg = f.mock_config(echo());
    let mut claude = cfg.local.agents[0].clone();
    claude.id = "claude".into();
    claude.name = String::new();
    cfg.local.agents.push(claude);
    let home = f.dir.path().join("home");
    let homes = NativeHomes {
        home: home.clone(),
        ..NativeHomes::default()
    };
    let r = Running::start_with(&f.paths, "1.0", cfg, fast(), |o| o.native = Some(homes));
    (r, home)
}

/// What Claude Code leaves behind, and what the mock agent replays of it.
fn leave(f: &Fixture, home: &Path, known: bool) -> PathBuf {
    let key: String =
        f.ws.chars()
            .map(|c| if c.is_ascii_alphanumeric() { c } else { '-' })
            .collect();
    let dir = home.join(".claude/projects").join(key);
    std::fs::create_dir_all(&dir).expect("projects");
    let path = dir.join(format!("{NATIVE}.jsonl"));
    let line = json!({"type": "user", "cwd": f.ws, "message": {"content": "made in the terminal"}});
    std::fs::write(&path, format!("{line}\n")).expect("transcript");
    let file = std::fs::File::options().write(true).open(&path);
    let old = SystemTime::now() - Duration::from_secs(3600);
    file.expect("open").set_modified(old).expect("time");
    if known {
        let dir = f.dir.path().join("mock-state/sessions");
        std::fs::create_dir_all(&dir).expect("state");
        let rec = json!({"session_id": NATIVE, "cwd": f.ws, "history": [{
            "sessionUpdate": "agent_message_chunk",
            "content": {"type": "text", "text": "earlier answer"},
        }]});
        std::fs::write(dir.join(format!("{NATIVE}.json")), rec.to_string()).expect("record");
    }
    path
}

fn rows(c: &mut Client, f: &Fixture) -> Vec<Value> {
    let r = c.ok("session/list", json!({ "cwd": f.ws }));
    r["sessions"].as_array().expect("sessions").clone()
}

fn load(id: &Value, f: &Fixture) -> Value {
    json!({ "sessionId": id, "cwd": f.ws, "mcpServers": [] })
}

#[test]
fn a_session_of_the_agents_own_program_is_listed_and_goes_on_in_place() {
    let f = Fixture::new();
    let (r, home) = host(&f);
    let path = leave(&f, &home, true);
    let before = std::fs::read(&path).expect("read");
    let mut c = Client::dial(&f.paths, "1.0", "");
    c.init(true);
    let own = c.new_session(&f.ws);

    let listed = rows(&mut c, &f);
    assert_eq!(listed.len(), 2, "{listed:?}");
    assert_eq!(listed[0]["sessionId"], json!(own));
    let row = &listed[1];
    assert_eq!(row["title"], "made in the terminal");
    assert_eq!(row["_meta"]["com.subagent/agentId"], "local:claude");
    assert_eq!(row["_meta"]["com.subagent/native"], true);
    assert_eq!(
        row["_meta"]["com.subagent/status"]["lastOutcome"],
        "history"
    );
    let id = row["sessionId"].clone();
    assert_eq!(rows(&mut c, &f)[1]["sessionId"], id, "the id stays");
    // Only looking keeps nothing.
    let all = c.ok("session/list", json!({}));
    assert_eq!(all["sessions"].as_array().map(Vec::len), Some(1));

    c.ok("session/load", load(&id, &f));
    let sid = id.as_str().expect("id").to_string();
    c.prompt(&sid, "now");
    let text = c.text();
    assert!(text.contains("earlier answer"), "{text}");
    assert!(text.contains("echo:now"), "{text}");

    // Now it is one of the Host's, once, and the file is as it was.
    let listed = rows(&mut c, &f);
    assert_eq!(listed.len(), 2, "{listed:?}");
    let row = listed.iter().find(|r| r["sessionId"] == id).expect("row");
    assert_eq!(row["_meta"]["com.subagent/native"], Value::Null);
    assert_eq!(row["title"], "made in the terminal");
    assert_eq!(std::fs::read(&path).expect("read"), before);
    drop(r);
}

#[test]
fn a_native_session_that_does_not_open_leaves_no_row() {
    let f = Fixture::new();
    let (_r, home) = host(&f);
    leave(&f, &home, false);
    let mut c = Client::dial(&f.paths, "1.0", "");
    c.init(true);
    let id = rows(&mut c, &f)[0]["sessionId"].clone();
    c.err("session/load", load(&id, &f));
    let all = c.ok("session/list", json!({}));
    assert_eq!(all["sessions"], json!([]));
    assert_eq!(rows(&mut c, &f)[0]["sessionId"], id);

    let unknown = c.err("session/load", load(&json!("s_nothing"), &f));
    assert!(unknown.to_string().contains("unknown session"), "{unknown}");
    // A client of another agent does not see it.
    let mut other = Client::dial(&f.paths, "1.0", "mock");
    other.init(true);
    assert_eq!(rows(&mut other, &f), Vec::<Value>::new());
}

#[test]
fn a_session_running_in_the_terminal_is_marked() {
    let f = Fixture::new();
    let (_r, home) = host(&f);
    leave(&f, &home, true);
    let running = home.join(".claude/sessions");
    std::fs::create_dir_all(&running).expect("dir");
    let pid = std::process::id();
    let text = json!({ "pid": pid, "sessionId": NATIVE }).to_string();
    std::fs::write(running.join(format!("{pid}.json")), text).expect("pid");
    let mut c = Client::dial(&f.paths, "1.0", "");
    c.init(true);
    let elsewhere = |c: &mut Client| rows(c, &f)[0]["_meta"]["com.subagent/openElsewhere"].clone();
    assert_eq!(elsewhere(&mut c), true);
    // Open here, it is this Host's own agent that has it.
    let id = rows(&mut c, &f)[0]["sessionId"].clone();
    c.ok("session/load", load(&id, &f));
    assert_eq!(elsewhere(&mut c), Value::Null);
}
