//! Earlier conversations written for the agent that takes over.

// clippy.toml allows these in test functions only, not in their helpers.
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod common;

use std::path::{Path, PathBuf};

use common::*;
use serde_json::{Value, json};
use sub_host::NativeHomes;

const HANDOFF: &str = "_com.subagent/session/handoff";
const CLAUDE: &str = "0b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a";
const PI: &str = "1b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a";

struct Setup {
    f: Fixture,
    home: PathBuf,
    dir: PathBuf,
}

impl Setup {
    fn new() -> Self {
        let f = Fixture::new();
        let home = f.dir.path().join("home");
        let dir = f.dir.path().join("state/handoff");
        Self { f, home, dir }
    }

    fn host(&self, deny: &[&str], outbox: Option<usize>) -> Running {
        let mut cfg = self.f.mock_config(echo());
        for id in ["claude", "pi"] {
            let mut agent = cfg.local.agents[0].clone();
            agent.id = id.into();
            agent.name = String::new();
            cfg.local.agents.push(agent);
        }
        cfg.policy.deny_paths = deny.iter().map(ToString::to_string).collect();
        let homes = NativeHomes {
            home: self.home.clone(),
            ..NativeHomes::default()
        };
        let dir = self.dir.clone();
        Running::start_with(&self.f.paths, "1.0", cfg, fast(), move |o| {
            o.native = Some(homes);
            o.handoff = Some(dir);
            if let Some(limit) = outbox {
                o.outbox_limit = limit;
            }
        })
    }

    fn client(&self) -> Client {
        let mut c = Client::dial(&self.f.paths, "1.0", "");
        c.init(true);
        c
    }

    /// Conversations of Claude Code and pi here, and one in another folder.
    fn leave(&self) {
        let key = |ws: &str| -> String {
            ws.chars()
                .map(|c| if c.is_ascii_alphanumeric() { c } else { '-' })
                .collect()
        };
        for (ws, words) in [
            (self.f.ws.as_str(), "claude goal"),
            ("/elsewhere", "private goal"),
        ] {
            let lines = [
                json!({"type": "user", "cwd": ws, "message": {"content": words}}),
                json!({"type": "assistant", "cwd": ws, "message": {"content": [
                    {"type": "thinking", "thinking": "hidden thought"},
                    {"type": "text", "text": "claude answer"},
                    {"type": "tool_use", "id": "t", "name": "Bash", "input": {"command": "make all"}},
                ]}}),
                json!({"type": "user", "cwd": ws, "message": {"content": [
                    {"type": "tool_result", "tool_use_id": "t", "is_error": true, "content": "hidden output"},
                ]}}),
                json!({"type": "assistant", "cwd": ws, "message": {"content": "API_KEY=hidden\nbye"}}),
            ];
            let dir = self.home.join(".claude/projects").join(key(ws));
            write(&dir.join(format!("{CLAUDE}.jsonl")), &lines);
        }
        let entry = |id: &str, parent: Option<&str>, role: &str, text: &str| {
            json!({"type": "message", "id": id, "parentId": parent,
                "message": {"role": role, "content": [{"type": "text", "text": text}]}})
        };
        let lines = [
            json!({"type": "session", "version": 3, "id": PI, "cwd": self.f.ws}),
            entry("a", None, "user", "pi goal"),
            entry("b", Some("a"), "assistant", "abandoned branch"),
            entry("c", Some("a"), "assistant", "pi answer"),
        ];
        let dir = self.home.join(".pi/agent/sessions/x");
        write(&dir.join(format!("2026-01-01_{PI}.jsonl")), &lines);
    }
}

fn write(path: &Path, lines: &[Value]) {
    std::fs::create_dir_all(path.parent().unwrap()).unwrap();
    let text: String = lines.iter().map(|line| format!("{line}\n")).collect();
    std::fs::write(path, text).unwrap();
}

fn params(c: &mut Client, sid: &str, project: bool) -> Value {
    let status = c.ok("_com.subagent/session/status", json!({ "sessionId": sid }));
    json!({ "sessionId": sid, "generation": status["generation"], "project": project })
}

/// The files of a handoff, by name.
fn files(made: &Value) -> Vec<(String, String)> {
    let dir = made["path"].as_str().expect("path");
    let mut files: Vec<_> = std::fs::read_dir(dir)
        .expect("folder")
        .map(|e| {
            let e = e.expect("entry");
            let text = std::fs::read_to_string(e.path()).expect("text");
            (e.file_name().into_string().expect("name"), text)
        })
        .collect();
    files.sort();
    files
}

#[test]
fn the_next_agent_gets_what_was_said_in_this_project() {
    let s = Setup::new();
    s.leave();
    let _r = s.host(&[], None);
    let mut c = s.client();
    let sid = c.new_session(&s.f.ws);
    c.prompt(&sid, "current goal");
    let open = c.new_session(&s.f.ws);
    c.prompt(&open, "open goal");
    let elsewhere = s.f.dir.path().join("other");
    std::fs::create_dir(&elsewhere).expect("dir");
    let elsewhere = c.new_session(&elsewhere.display().to_string());
    c.prompt(&elsewhere, "private goal");

    let p = params(&mut c, &sid, true);
    let made = c.ok(HANDOFF, p);
    assert_eq!(made["conversations"], 4);
    let files = files(&made);
    let names: Vec<&str> = files.iter().map(|(name, _)| name.as_str()).collect();
    assert_eq!(names.len(), 5, "{names:?}");
    let text = |part: &str| {
        let found = files.iter().find(|(name, _)| name.contains(part));
        found.expect(part).1.as_str()
    };
    let current = text("current.md");
    assert!(current.contains("## User\n\ncurrent goal"), "{current}");
    assert!(
        current.contains("## Assistant\n\necho:current goal"),
        "{current}"
    );
    assert!(text("-mock-").contains("echo:open goal"));
    let claude = text("-claude-");
    for part in [
        "claude goal",
        "claude answer",
        "- Tool: make all (failed)",
        "bye",
    ] {
        assert!(claude.contains(part), "{claude}");
    }
    let pi = text("-pi-");
    assert!(pi.contains("pi goal") && pi.contains("pi answer"), "{pi}");
    let index = text("index.md");
    assert!(
        index.contains("claude goal") && index.contains("current.md"),
        "{index}"
    );
    for (name, text) in &files {
        for word in ["hidden", "private goal", "abandoned"] {
            assert!(!text.contains(word), "{name}: {text}");
        }
    }

    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let path = PathBuf::from(made["path"].as_str().expect("path"));
        let mode = |p: &Path| p.metadata().expect("metadata").permissions().mode() & 0o777;
        assert_eq!(mode(&path), 0o700);
        assert_eq!(mode(&path.join("current.md")), 0o600);
    }

    let p = params(&mut c, &sid, false);
    let alone = c.ok(HANDOFF, p);
    assert_eq!(alone["conversations"], 1);
    assert_ne!(alone["path"], made["path"]);
}

#[test]
fn paths_closed_to_agents_stay_closed_in_a_handoff() {
    let s = Setup::new();
    s.leave();
    let claude = s.home.join(".claude").display().to_string();
    let r = s.host(&[&claude], None);
    let mut c = s.client();
    let sid = c.new_session(&s.f.ws);
    c.prompt(&sid, "current goal");
    let p = params(&mut c, &sid, true);
    let made = c.ok(HANDOFF, p);
    assert_eq!(made["conversations"], 2);
    assert!(files(&made).iter().all(|(_, t)| !t.contains("claude goal")));
    drop(c);
    drop(r);

    // Nor is anything written where the agent could not read it.
    let state = s.dir.display().to_string();
    let _r = s.host(&[&state], None);
    let mut c = s.client();
    let sid = c.new_session(&s.f.ws);
    c.prompt(&sid, "current goal");
    let p = params(&mut c, &sid, true);
    let refused = c.err(HANDOFF, p);
    assert!(refused.to_string().contains("denied"), "{refused}");
}

#[test]
fn a_handoff_needs_an_attached_session_with_messages() {
    let s = Setup::new();
    let _r = s.host(&[], None);
    let mut c = s.client();
    let sid = c.new_session(&s.f.ws);
    let p = params(&mut c, &sid, true);
    let empty = c.err(HANDOFF, p.clone());
    assert!(empty.to_string().contains("no messages"), "{empty}");
    assert_eq!(std::fs::read_dir(&s.dir).unwrap().count(), 0, "left over");
    let mut other = s.client();
    let refused = other.err(HANDOFF, p);
    assert!(refused.to_string().contains("not attached"), "{refused}");
    let mut plain = Client::dial(&s.f.paths, "1.0", "");
    plain.init(false);
    plain.err(HANDOFF, json!({ "sessionId": sid, "project": true }));
}

#[test]
fn a_long_session_says_that_its_start_is_missing() {
    let s = Setup::new();
    let _r = s.host(&[], Some(64 << 10));
    let mut c = s.client();
    let sid = c.new_session(&s.f.ws);
    for n in 0..12 {
        c.prompt(&sid, &format!("step {n} {}", "x ".repeat(700)));
    }
    let p = params(&mut c, &sid, false);
    let made = c.ok(HANDOFF, p);
    let files = files(&made);
    let current = &files[0].1;
    assert!(current.contains("step 11"));
    assert!(current.contains("the start is missing"), "{current}");
}
