//! Finding the conversations of the agents' own programs.

use std::path::Path;
use std::time::{Duration, SystemTime};

use serde_json::json;
use sub_gate::{NativeSession, claude_project_key, native_root, native_sessions};

use crate::support::Home;

const A: &str = "0b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a";
const B: &str = "1b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5b";
const C: &str = "2b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5c";
const D: &str = "3b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5d";

fn write(path: &Path, records: &[serde_json::Value], age: u64) {
    std::fs::create_dir_all(path.parent().unwrap()).unwrap();
    let text: String = records.iter().map(|r| format!("{r}\n")).collect();
    std::fs::write(path, text).unwrap();
    let file = std::fs::File::options().write(true).open(path).unwrap();
    file.set_modified(SystemTime::now() - Duration::from_secs(age))
        .unwrap();
}

fn find(home: &Home, agent: &str) -> Vec<NativeSession> {
    native_sessions(
        &native_root(&home.path, agent).unwrap(),
        agent,
        &home.ws,
        50,
    )
}

fn brief(found: &[NativeSession]) -> Vec<(&str, &str, bool)> {
    found
        .iter()
        .map(|s| (s.id.as_str(), s.title.as_str(), s.open))
        .collect()
}

#[test]
fn claude_sessions_have_their_titles_and_empty_ones_are_left_out() {
    let home = Home::new(&[]);
    let dir = home.path.join(".claude/projects");
    let dir = dir.join(claude_project_key(&home.ws));
    let file = |id: &str| dir.join(format!("{id}.jsonl"));
    let user = |text: &str| json!({"type": "user", "cwd": home.ws, "message": {"role": "user", "content": text}});
    write(
        &file(A),
        &[
            json!({"type": "user", "isMeta": true, "cwd": home.ws, "message": {"content": "Caveat"}}),
            user("<command-name>/clear</command-name>"),
            user("fix the\n\u{1b}[31mparser"),
        ],
        300,
    );
    write(
        &file(B),
        &[
            user("first words"),
            json!({"type": "ai-title", "aiTitle": "Old name"}),
            json!({"type": "ai-title", "aiTitle": "New name"}),
        ],
        200,
    );
    // Nobody typed anything in this one.
    write(&file(C), &[json!({"type": "mode", "cwd": home.ws})], 100);
    // Another folder with the same name for Claude Code.
    // Windows may give the temporary folder a short name, which it does not go by.
    let real = home.ws.canonicalize().unwrap();
    let real = real.to_str().unwrap().trim_start_matches(r"\\?\");
    let twin = real.replace(std::path::MAIN_SEPARATOR, "-");
    assert_eq!(
        claude_project_key(Path::new(&twin)),
        claude_project_key(&home.ws)
    );
    write(
        &file(D),
        &[json!({"type": "user", "cwd": twin, "message": {"content": "other"}})],
        100,
    );
    assert_eq!(
        brief(&find(&home, "claude")),
        [(B, "New name", false), (A, "fix the [31mparser", false)]
    );

    // A running Claude Code says which session it has open.
    let running = home.path.join(".claude/sessions");
    let pid = std::process::id();
    write(
        &running.join(format!("{pid}.json")),
        &[json!({"pid": pid, "sessionId": A})],
        0,
    );
    let found = find(&home, "claude");
    assert_eq!(
        found.iter().map(|s| s.open).collect::<Vec<_>>(),
        [false, true]
    );
}

#[test]
fn codex_sessions_of_this_folder_without_its_helpers() {
    let home = Home::new(&[]);
    let at = |id: &str, meta: serde_json::Value, age| {
        let mut meta = meta;
        meta["id"] = id.into();
        let path = home.path.join(format!(
            ".codex/sessions/2026/12/29/rollout-2026-12-29T10-00-00-{id}.jsonl"
        ));
        let records = [
            json!({"type": "session_meta", "payload": meta}),
            json!({"type": "response_item", "payload": {"type": "message", "role": "user", "content": [{"text": "injected"}]}}),
            json!({"type": "event_msg", "payload": {"type": "user_message", "message": "typed"}}),
        ];
        write(&path, &records, age);
    };
    at(A, json!({"cwd": home.ws, "source": "cli"}), 1);
    at(
        B,
        json!({"cwd": home.ws, "source": {"subagent": {"review": {}}}}),
        1,
    );
    at(
        C,
        json!({"cwd": home.ws, "thread_source": "tui_side_chat"}),
        1,
    );
    at(D, json!({"cwd": "/elsewhere", "source": "cli"}), 1);
    assert_eq!(brief(&find(&home, "codex")), [(A, "typed", true)]);
}

#[test]
fn pi_and_omp_sessions_newest_first_up_to_the_limit() {
    let home = Home::new(&[]);
    for agent in ["pi", "omp"] {
        for (id, age) in [(A, 900), (B, 600), (C, 700)] {
            let path = home
                .path
                .join(format!(".{agent}/agent/sessions/--w--/2026_{id}.jsonl"));
            let records = [
                json!({"type": "session", "id": id, "cwd": home.ws}),
                json!({"type": "message", "message": {"role": "user", "content": [{"type": "text", "text": id}]}}),
            ];
            write(&path, &records, age);
        }
        let root = native_root(&home.path, agent).unwrap();
        let found = native_sessions(&root, agent, &home.ws, 2);
        assert_eq!(brief(&found), [(B, B, false), (C, C, false)]);
    }
    assert_eq!(native_root(&home.path, "agy"), None);
}

#[cfg(unix)]
#[test]
fn a_link_is_not_followed_out_of_the_folder() {
    let home = Home::new(&[]);
    let real = home.path.join("secret.jsonl");
    let records = [
        json!({"type": "session", "id": A, "cwd": home.ws}),
        json!({"type": "message", "message": {"role": "user", "content": "x"}}),
    ];
    write(&real, &records, 900);
    let dir = home.path.join(".pi/agent/sessions/--w--");
    std::fs::create_dir_all(&dir).unwrap();
    std::os::unix::fs::symlink(&real, dir.join(format!("2026_{A}.jsonl"))).unwrap();
    assert_eq!(find(&home, "pi"), []);
}
