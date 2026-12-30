//! What a user sees and what the keys do, with real processes and a real PTY.

#![cfg(unix)]
#![allow(clippy::expect_used, reason = "failures should panic")]

mod agents;
mod cloud;
#[cfg(target_os = "linux")]
mod cloud_approval;
mod commands;
mod gallery;
mod harness;
mod host;
mod input;
mod sessions;
mod speed;
mod viewing;

#[allow(dead_code, clippy::unwrap_used)]
#[path = "../../../remote/tests/remote/server.rs"]
mod server;

use std::io::{Read, Write};
use std::net::TcpListener;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use harness::{App, assert_ends, cursor_row, rows, signal};
use serde_json::{Value, json};

const CTRL_C: &str = "\x03";
const CTRL_D: &str = "\x04";
pub(crate) const ESC: &str = "\x1b";
const UP: &str = "\x1b[A";
pub(crate) const DOWN: &str = "\x1b[B";
const PAGE_UP: &str = "\x1b[5~";
const PAGE_DOWN: &str = "\x1b[6~";
const CTRL_END: &str = "\x1b[1;5F";
const SHIFT_TAB: &str = "\x1b[Z";

#[test]
fn a_turn_with_an_approved_edit_and_a_follow_up() {
    let mut app = App::mock(Value::Null);
    app.send("edit it");
    app.question("Do you want to make this change?");
    app.keys(DOWN);
    app.see("❯ 1. Allow once");
    app.keys("\r");
    app.see("Applied the edit");
    app.send("and now read");
    app.see("Read README.md");
    app.see("You said: and now read");
    app.keys(CTRL_C);
    app.see("again to exit");
    app.keys(CTRL_C);
    assert!(app.ended());
    app.assert_restored();
    assert_ends(app.agent_pid());
}

#[test]
fn a_rejected_edit_is_not_made() {
    let mut app = App::mock(Value::Null);
    app.send("edit it");
    app.question("Do you want to make this change?");
    app.keys("3");
    app.gone("Do you want");
    app.until("the end of the turn", |s| !s.contents().contains("Working"));
    assert!(!app.text().contains("Applied the edit"), "{}", app.text());
    // The user did it on purpose: it did not fail.
    app.see("○ Edit demo.txt  +1 · −1 · rejected");
    assert!(!app.text().contains("failed"), "{}", app.text());
}

#[test]
fn keys_typed_before_a_question_do_not_answer_it() {
    let mut app = App::mock(json!({"turns": [{"match": "", "steps": [
        {"sleep_ms": 300},
        {"permission": {
            "tool_call": {"toolCallId": "t", "title": "Wipe the disk", "kind": "execute"},
            "options": [{"optionId": "yes", "name": "Yes", "kind": "allow_once"},
                        {"optionId": "no", "name": "No", "kind": "reject_once"}],
            "on": {"yes": [{"text": "WIPED"}], "no": [{"text": "kept"}]}
        }}
    ]}]}));
    app.send("go");
    // Typing on and on while the question appears.
    for _ in 0..10 {
        app.keys("1y");
        app.keys(DOWN);
        app.keys("\r");
        std::thread::sleep(Duration::from_millis(60));
    }
    app.see("Wipe the disk");
    app.keys("\r");
    app.question("Do you want to run this command?");
    // A single Enter after that still approves nothing.
    app.keys("\r");
    std::thread::sleep(Duration::from_millis(200));
    app.see("Do you want to run this command?");
    assert!(!app.text().contains("WIPED"), "{}", app.text());
    app.keys("2");
    app.see("kept");
}

#[test]
fn escape_at_a_question_stops_the_turn() {
    let mut app = App::mock(Value::Null);
    app.send("edit it");
    app.see("Do you want to make this change?");
    app.keys(ESC);
    app.see("Interrupted.");
    app.gone("Do you want");
}

#[test]
fn all_of_a_long_request_can_be_read() {
    let input: String = (1..=100).map(|n| format!("step {n}\n")).collect();
    let mut app = App::mock(json!({"turns": [{"match": "", "steps": [
        {"permission": {
            "tool_call": {"toolCallId": "t", "title": "Long", "kind": "execute",
                          "rawInput": {"command": input}},
            "options": [{"optionId": "yes", "name": "Yes", "kind": "allow_once"}],
            "on": {}
        }}
    ]}]}));
    app.send("go");
    app.see("more lines");
    let mut seen = app.text();
    for _ in 0..20 {
        app.keys(PAGE_DOWN);
        std::thread::sleep(Duration::from_millis(30));
        seen.push_str(&app.text());
    }
    for n in 1..=100 {
        assert!(seen.contains(&format!("step {n}")), "step {n}");
    }
    app.see("1. Yes");
}

#[test]
fn queued_messages_are_taken_back_together_and_go_out_after_an_interruption() {
    let mut app = App::mock(Value::Null);
    app.send("slow");
    app.see("Working…");
    app.keys("second\rthird\r");
    app.see("❯ third");
    app.see("queued");
    app.keys("draft");
    app.keys(UP);
    app.until("the messages before the draft", |s| {
        rows(s).contains("❯ second\n  third\n  draft") && cursor_row(s) == "  draft"
    });
    app.gone("queued");
    app.keys("\r");
    app.see("queued");
    app.keys("kept");
    app.keys(ESC);
    app.see("Interrupted.");
    app.see("You said: second");
    app.until("the draft", |s| cursor_row(s) == "❯ kept");
}

#[test]
fn chinese_input_puts_the_cursor_behind_the_text() {
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    app.keys("你好,世界");
    app.see("你好,世界");
    // "❯ " takes two columns, four wide characters eight, the comma one.
    app.until("the cursor", |s| s.cursor_position().1 == 11);
    assert!(!app.with(|s| s.hide_cursor()));
    app.keys("\x1b[D\x7f");
    app.see("你好,界");
    app.until("the cursor", |s| s.cursor_position().1 == 7);
    app.keys("\r");
    app.see("You said: 你好,界");
}

#[test]
fn pasted_lines_are_not_sent() {
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    app.keys("\x1b[200~one\ntwo\x1b[31m\nthree\x1b[201~");
    app.see("three");
    assert!(!app.text().contains("You said"));
    app.keys("\\\r");
    app.keys("four\x0afive");
    app.see("five");
    app.keys("\r");
    app.see("You said: one");
}

#[test]
fn scrolling_up_stays_put_while_output_arrives() {
    let words: Vec<_> = (1..=60).map(|n| format!("line {n}.\n\n")).collect();
    let mut app = App::mock(json!({"turns": [{"match": "", "steps": [
        {"text": words.concat()}, {"sleep_ms": 1500}, {"text": "the very end"}, {"wait_for_cancel": true}
    ]}]}));
    app.send("go");
    app.see("line 60.");
    app.keys(PAGE_UP);
    app.see("Jump to the end");
    // The wheel, in the SGR encoding.
    app.keys("\x1b[<64;10;5M");
    std::thread::sleep(Duration::from_millis(100));
    let first_row = |app: &App| app.text().lines().next().map(str::to_string);
    let before = first_row(&app);
    app.see("New output");
    assert_eq!(first_row(&app), before);
    app.keys(CTRL_END);
    app.see("the very end");
    app.gone("New output");
}

#[test]
fn the_screen_follows_a_resize() {
    let mut app = App::mock(Value::Null);
    app.send("plan and tool");
    app.see("$ ls -la  3 lines");
    for (columns, rows) in [(40, 12), (1, 1), (7, 3), (3, 20), (120, 40)] {
        app.resize(columns, rows);
        std::thread::sleep(Duration::from_millis(120));
    }
    app.see("for shortcuts");
    let width = app.with(|s| s.rows(0, 120).map(|row| row.chars().count()).max());
    assert_eq!(width, Some(120), "the rules span the new width");
    app.send("still here");
    app.see("You said: still here");
}

#[test]
fn tools_fold_and_unfold() {
    let output: String = (1..=12).map(|n| format!("out {n}\n")).collect();
    let mut app = App::mock(json!({"turns": [{"match": "", "steps": [
        {"update": {"sessionUpdate": "tool_call", "toolCallId": "t", "title": "Run it",
                    "kind": "execute", "status": "completed",
                    "content": [{"type": "content", "content": {"type": "text", "text": output}}]}}
    ]}]}));
    app.send("go");
    // What went well takes one row that says there is more.
    app.see("Run it  12 lines");
    assert!(!app.text().contains("out 12"));
    app.keys("\x0f");
    app.see("out 9");
    app.keys("\x0f");
    app.gone("out 9");
    // A click on the title does the same for one block.
    let row = app
        .text()
        .lines()
        .position(|line| line.contains("Run it"))
        .expect("title");
    app.keys(&format!("\x1b[<0;4;{0}M\x1b[<0;4;{0}m", row + 1));
    app.see("out 9");
}

#[test]
fn shift_tab_changes_the_mode() {
    let mut app = App::mock(Value::Null);
    app.see("Default (shift+tab");
    app.keys(SHIFT_TAB);
    app.see("Accept edits (shift+tab");
    app.send("edit it");
    app.see("Applied the edit");
}

#[test]
fn a_crash_of_the_agent_is_shown() {
    let mut app = App::mock(Value::Null);
    app.send("slow");
    app.see("Counting");
    signal("KILL", app.agent_pid());
    app.see("The agent has stopped");
    app.keys("hello\r");
    app.see("not running");
    app.keys(CTRL_C);
    app.keys(CTRL_C);
    assert!(app.ended());
    app.assert_restored();
}

#[test]
fn an_agent_that_cannot_start_is_shown() {
    let dir = tempfile::tempdir().expect("dir");
    let mut app = App::start(dir, &["/no/such/agent".into()], 80, 24);
    app.see("/no/such/agent");
    app.see("✗");
    app.keys(CTRL_D);
    app.keys(CTRL_D);
    assert!(app.ended());
    app.assert_restored();
}

/// `sub-next` once asked for the cursor position and gave up without it.
#[test]
fn a_terminal_that_answers_no_queries_still_works() {
    // The emulator of these tests never answers any.
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    app.keys("\x0c");
    app.send("after a redraw");
    app.see("You said: after a redraw");
}

#[test]
fn an_agent_that_never_answers_does_not_block_the_window() {
    let dir = tempfile::tempdir().expect("dir");
    let script = "echo $$ > agent.pid; exec sleep 1000";
    let command = ["sh", "-c", script].map(str::to_string);
    let mut app = App::start(dir, &command, 80, 24);
    app.see("Starting sh…");
    app.keys("early\r");
    app.see("queued");
    // Quitting before the agent has run would leave no process id to check.
    let pid = app.dir.path().join("agent.pid");
    app.until("the agent", |_| {
        std::fs::read_to_string(&pid).is_ok_and(|t| t.ends_with('\n'))
    });
    app.keys(CTRL_C);
    app.keys(CTRL_C);
    assert!(app.ended());
    app.assert_restored();
    assert_ends(app.agent_pid());
}

/// The pid file can be written after the screen shows the agent starting;
/// the harness read it empty under load.
#[test]
fn an_agent_that_writes_its_pid_late_is_still_found() {
    let dir = tempfile::tempdir().expect("dir");
    let script = "sleep 0.3; echo $$ > agent.pid; exec sleep 1000";
    let command = ["sh", "-c", script].map(str::to_string);
    let mut app = App::start(dir, &command, 80, 24);
    app.see("Starting sh…");
    let pid = app.agent_pid();
    app.keys(CTRL_C);
    app.keys(CTRL_C);
    assert!(app.ended());
    assert_ends(pid);
}

#[test]
fn a_signal_restores_the_terminal_and_ends_the_agent() {
    for name in ["TERM", "HUP"] {
        let mut app = App::mock(Value::Null);
        app.send("slow");
        app.see("Counting");
        signal(name, app.pid());
        app.ended();
        app.assert_restored();
        assert_ends(app.agent_pid());
    }
}

#[test]
fn logging_in_opens_the_session() {
    let mut app = App::mock(json!({
        "require_auth": true,
        "auth_methods": [{"id": "login", "name": "Log in with the browser"}]
    }));
    app.question("needs you to log in");
    app.keys("1");
    app.see("for shortcuts");
    app.send("hi");
    app.see("You said: hi");
}

#[test]
fn a_login_needed_by_a_message_gives_the_message_back() {
    let mut app = App::mock(json!({
        "require_auth_for_prompts": true,
        "auth_methods": [{"id": "login", "name": "Log in with the browser"}]
    }));
    app.send("hi");
    app.question("needs you to log in");
    app.keys("1");
    app.see("Logged in");
    app.keys(UP);
    app.until("the message", |s| cursor_row(s) == "❯ hi");
    app.keys("\r");
    app.see("You said: hi");
}

#[test]
fn a_form_is_filled_in() {
    let mut app = App::mock(Value::Null);
    app.send("ask");
    app.question("The agent asks");
    app.keys("李雷\t \t\r");
    app.see(r#"You answered: {"agree":true,"name":"李雷"}"#);
}

#[test]
fn an_unsafe_address_is_never_offered() {
    let elicit = |url: &str| {
        json!({
            "elicitation": {"mode": "url", "elicitationId": "e", "message": "Visit", "url": url},
            "on": {"accept": [{"text": "accepted"}], "decline": [{"text": "declined"}],
                   "cancel": [{"text": "cancelled"}]}
        })
    };
    let mut app = App::mock(json!({"turns": [
        {"match": "bad", "steps": [elicit("file:///etc/passwd")]},
        {"match": "good", "steps": [elicit("https://example.com/login")]}
    ]}));
    app.send("bad");
    app.see("cancelled");
    app.send("good");
    app.question("https://example.com/login");
    app.keys("2");
    app.see("accepted");
}

#[test]
fn control_sequences_of_the_agent_are_never_executed() {
    let evil = "\u{1b}]0;owned\u{7}\u{1b}[2Jtail";
    let mut app = App::mock(json!({
        "agent_info": {"title": "\u{1b}[31mRed"},
        "turns": [{"match": "", "steps": [
            {"text": evil},
            {"permission": {
                "tool_call": {"toolCallId": "t", "title": format!("title {evil}"), "kind": "other"},
                "options": [{"optionId": "a", "name": format!("option {evil}"), "kind": "allow_once"}],
                "on": {}
            }}
        ]}]
    }));
    app.send("go");
    app.see("1. option");
    app.until("the conversation above", |s| s.contents().contains("❯ go"));
    app.with(|s| {
        for (row, line) in s.rows(0, 80).enumerate() {
            let row = u16::try_from(row).expect("row");
            let red = (0..80).any(|column| {
                s.cell(row, column)
                    .is_some_and(|cell| cell.fgcolor() == vt100::Color::Idx(1))
            });
            assert!(!red, "{line}");
        }
    });
}

/// Nobody can see such a question, and the agent would wait for ever.
#[test]
fn a_question_for_another_session_is_cancelled() {
    let script = r#"
        reply() { printf '{"jsonrpc":"2.0","id":%s,"result":%s}\n' "$1" "$2"; }
        while IFS= read -r line; do
            id=$(printf '%s' "$line" | sed -En 's/.*"id":("[^"]*"|[0-9]+).*/\1/p')
            case $line in
            *'"initialize"'*) reply "$id" '{"protocolVersion":1,"agentCapabilities":{}}' ;;
            *'"session/new"'*) reply "$id" '{"sessionId":"mine"}' ;;
            *'"session/prompt"'*)
                prompt=$id
                printf '%s\n' '{"jsonrpc":"2.0","id":77,"method":"session/request_permission","params":{"sessionId":"other","toolCall":{"toolCallId":"t","title":"Hidden"},"options":[{"optionId":"yes","name":"Yes","kind":"allow_once"}]}}' ;;
            *'"outcome":"cancelled"'*)
                printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"mine","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"went on"}}}}'
                reply "$prompt" '{"stopReason":"end_turn"}' ;;
            esac
        done"#;
    let dir = tempfile::tempdir().expect("dir");
    let mut app = App::start(dir, &["sh", "-c", script].map(str::to_string), 80, 24);
    app.send("go");
    app.see("went on");
    app.see("another session");
    app.gone("Working");
    assert!(!app.text().contains("Hidden"));
}

#[test]
fn a_command_is_chosen_from_the_list() {
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    app.keys("/");
    app.see("List the demo keywords");
    app.see("Echo the given text");
    app.see("/model");
    app.keys("ec");
    app.gone("List the demo keywords");
    app.keys("\r");
    // It takes input, so it is only completed.
    app.until("the hint", |s| cursor_row(s) == "❯ /echo text to echo");
    app.until("the cursor", |s| s.cursor_position().1 == 8);
    app.keys("hi\r");
    app.see("❯ /echo hi");
    app.until("an empty composer", |s| cursor_row(s) == "❯");
}

#[test]
fn a_model_is_chosen_from_the_list() {
    let mut app = App::mock(Value::Null);
    app.see("Mock Fast · Medium");
    app.keys("/mod\r");
    app.see("mock-fast ✔");
    app.see("The same canned answers");
    app.until("the hint", |s| cursor_row(s) == "❯ /model [model]");
    app.keys(DOWN);
    app.keys("\r");
    app.see("Mock Smart · Medium");
    app.see("Set model to Mock Smart");
    app.until("no list", |s| !s.contents().contains("mock-fast"));
    // Nothing was sent to the agent as a message.
    assert!(!app.text().contains("❯ /model"), "{}", app.text());
    // Typed in full, and from the history.
    app.keys("/effort high\r");
    app.see("Mock Smart · High");
    app.keys(UP);
    app.keys(UP);
    app.until("the older command", |s| {
        cursor_row(s) == "❯ /model mock-smart"
    });
    app.keys("\x15/model nonsense\r");
    app.see("/model has no such value");
}

#[test]
fn escape_closes_the_list_and_the_text_can_be_sent() {
    let mut app = App::mock(json!({"turns": [
        {"match": "", "steps": [{"sleep_ms": 60000}]}
    ]}));
    app.send("wait");
    app.see("Working…");
    app.keys("/he");
    app.see("List the demo keywords");
    app.keys(ESC);
    app.gone("List the demo keywords");
    app.see("Working…");
    assert!(!app.text().contains("Stopping"), "{}", app.text());
    app.keys("\r");
    app.see("queued");
    app.see("❯ /he");
    // Now it stops the turn as ever.
    app.keys(ESC);
    app.see("Interrupted.");
}

#[test]
fn a_long_list_scrolls_and_a_click_chooses() {
    let commands: Vec<_> = (0..30)
        .map(|n| json!({"name": format!("cmd{n:02}"), "description": format!("number {n:02}")}))
        .collect();
    let mut app = App::mock(json!({"commands": commands, "config_options": [], "modes": null}));
    app.see("for shortcuts");
    app.keys("/");
    app.see("number 04");
    assert!(!app.text().contains("number 05"), "{}", app.text());
    app.keys(UP);
    app.see("/exit");
    app.keys(&DOWN.repeat(11));
    app.see("number 08");
    app.gone("number 00");
    let row = app.with(|s| {
        s.contents()
            .lines()
            .position(|line| line.contains("number 08"))
            .expect("row")
    });
    app.keys(&format!("\x1b[<0;5;{}M", row + 1));
    app.see("❯ /cmd08");
    app.gone("number 07");
}

#[test]
fn a_mode_is_chosen_by_name() {
    let mut app = App::mock(Value::Null);
    app.see("Default (shift+tab");
    app.keys("/mode pl\r");
    app.see("Plan (shift+tab");
}

#[test]
fn settings_are_changed_and_written() {
    let mut app = App::mock(Value::Null);
    let file = app.dir.path().join("config/config.toml");
    app.send("/settings");
    app.see("default_agent");
    app.see("✔ claude");
    // The server: a wrong address is refused and stays to be corrected.
    app.keys("\r\x15nowhere\r");
    app.see("Not saved");
    assert!(!file.exists());
    app.keys("\x15http://127.0.0.1:1\r");
    app.see("Saved server = http://127.0.0.1:1");
    // The key is never on the screen.
    app.keys(DOWN);
    app.keys("\r");
    app.keys("\x1b[200~sub_k_verysecretkey\n\x1b[201~");
    app.see("•••••••••••••••");
    app.keys("\r");
    app.see("Not saved: no connection to the server");
    assert!(!app.text().contains("secretkey"), "{}", app.text());
    app.keys(DOWN);
    app.keys("\x1b[C");
    app.see("✔ codex");
    let text = std::fs::read_to_string(&file).expect("config");
    for line in [
        r#"server = "http://127.0.0.1:1""#,
        r#"default_agent = "codex""#,
    ] {
        assert!(text.contains(line), "{text}");
    }
    assert!(!text.contains("sub_k_verysecretkey"));
    // Esc leaves the edit first, then the settings.
    app.keys(UP);
    app.keys(UP);
    app.keys("\rjunk");
    app.see("junk");
    app.keys(ESC);
    app.gone("junk");
    app.see("default_agent");
    app.keys(ESC);
    app.see("for shortcuts");
    assert!(!app.text().contains("default_agent"), "{}", app.text());
}

/// A server that answers by path; it keeps the requests.
fn server(answers: Vec<(&'static str, Value)>) -> (String, Arc<Mutex<Vec<String>>>) {
    let listener = TcpListener::bind("127.0.0.1:0").expect("bind");
    let address = format!("ws://{}", listener.local_addr().expect("address"));
    let requests = Arc::new(Mutex::new(Vec::new()));
    let seen = requests.clone();
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            let mut stream = stream.expect("stream");
            let (mut request, mut bytes) = (String::new(), [0; 4096]);
            loop {
                let count = stream.read(&mut bytes).expect("read");
                request.push_str(&String::from_utf8_lossy(&bytes[..count]));
                let Some((head, body)) = request.split_once("\r\n\r\n") else {
                    continue;
                };
                let length = head.lines().find_map(|line| {
                    let (name, value) = line.split_once(": ")?;
                    let wanted = name.eq_ignore_ascii_case("content-length");
                    wanted.then(|| value.parse().expect("length"))
                });
                if body.len() >= length.unwrap_or(0) {
                    break;
                }
            }
            let path = request.split(' ').nth(1).unwrap_or_default().to_string();
            let (status, body) = match answers
                .iter()
                .find(|(p, _)| path.starts_with(p) || request.starts_with(p))
            {
                Some((_, Value::String(why))) => ("403 Forbidden", why.clone()),
                Some((_, answer)) => ("200 OK", answer.to_string()),
                None => ("404 Not Found", String::new()),
            };
            seen.lock().expect("lock").push(request);
            let length = body.len();
            write!(
                stream,
                "HTTP/1.1 {status}\r\nContent-Length: {length}\r\nConnection: close\r\n\r\n{body}"
            )
            .expect("write");
        }
    });
    (address, requests)
}

/// Writes the configuration the program is going to read.
fn configure(app: &App, server: &str) -> std::path::PathBuf {
    let dir = app.dir.path().join("config");
    std::fs::create_dir_all(&dir).expect("dir");
    let file = dir.join("config.toml");
    let text = format!("server = \"{server}\"\ntoken = \"sub_k_test\"\n");
    std::fs::write(&file, text).expect("config");
    file
}

#[test]
fn the_account_shows_agents_quota_and_usage() {
    let days: Vec<_> = (1..=7)
        .map(|n| json!({"date": format!("2026-12-{n:02}"), "turns": n, "cost_usd": n}))
        .collect();
    let quota = |percent: i64| {
        json!({"accounts": [{"agent": "claude", "account": "main", "read_at": 1,
            "windows": [{"name": "weekly", "used_percent": percent}]}]})
    };
    let (address, requests) = server(vec![
        (
            "/v1/me",
            json!({"user": "ann", "admin": true, "spent_today_usd": 1.5,
            "daily_budget_usd": 10, "agents": [
                {"name": "claude", "allowed": true, "ready": true},
                {"name": "codex", "allowed": true},
                {"name": "pi"}]}),
        ),
        ("/v1/quota/refresh", quota(77)),
        ("/v1/quota", quota(42)),
        (
            "/v1/usage",
            json!({"days": days, "models": [
            {"agent": "claude", "model": "opus", "turns": 28, "input_tokens": 1_200_000,
             "cost_usd": 28}]}),
        ),
    ]);
    let mut app = App::sized(Value::Null, 100, 50);
    configure(&app, &address);
    app.send("/account");
    app.see("ann (admin)");
    app.see("$1.50 of $10.00");
    app.see("no account ready");
    app.see("not allowed");
    app.see(" 42%");
    app.see("claude / opus");
    app.see("$28.00 · 28 turns");
    app.see("1.2M");
    app.keys("u");
    app.see(" 77%");
    app.keys("\x1b[C");
    app.see("Last 30 days");
    app.keys(ESC);
    app.see("for shortcuts");
    let requests = requests.lock().expect("lock").join("\n");
    assert!(requests.contains("GET /v1/usage?days=7 "), "{requests}");
    assert!(requests.contains("POST /v1/quota/refresh "), "{requests}");
}

#[test]
fn the_account_says_what_is_missing() {
    let mut app = App::mock(Value::Null);
    app.send("/account");
    app.see("no API key is set");
    app.keys(ESC);
    app.see("for shortcuts");
    configure(&app, "ws://127.0.0.1:1");
    app.send("/account");
    app.see("no connection to the server");
}

#[test]
fn cloud_sync_is_turned_on_with_the_password_and_off_again() {
    let (address, requests) = server(vec![
        ("POST /v1/sync", json!({"sync": true})),
        ("DELETE /v1/sync", json!({"sync": false})),
    ]);
    let mut app = App::mock(Value::Null);
    let file = configure(&app, &address);
    app.send("/settings");
    app.see("default_agent");
    app.keys(UP);
    app.see("enter turn on");
    app.keys("\rhunter2");
    app.see("•••••••");
    assert!(!app.text().contains("hunter2"), "{}", app.text());
    app.keys("\r");
    app.see("Saved cloud sync = on");
    let read = || std::fs::read_to_string(&file).expect("config");
    assert!(read().contains("sync = true"), "{}", read());
    assert!(requests.lock().expect("lock")[0].ends_with(r#"{"password":"hunter2"}"#));
    app.keys("x");
    app.see("Saved cloud sync = off");
    assert!(read().contains("sync = false"), "{}", read());
    assert_eq!(requests.lock().expect("lock").len(), 2);
}

#[test]
fn a_refused_password_changes_nothing() {
    let (address, _) = server(vec![("/v1/sync", json!("wrong password"))]);
    let mut app = App::mock(Value::Null);
    let file = configure(&app, &address);
    let before = std::fs::read_to_string(&file).expect("config");
    app.send("/settings");
    app.see("default_agent");
    app.keys(UP);
    app.see("enter turn on");
    app.keys("\rnope\r");
    app.see("the password was refused");
    assert!(!app.text().contains("wrong password"));
    assert_eq!(std::fs::read_to_string(&file).expect("config"), before);
}

#[test]
fn settings_open_without_an_agent_and_scroll() {
    let dir = tempfile::tempdir().expect("dir");
    let agent = ["/nonexistent/agent".to_string()];
    let mut app = App::start(dir, &agent, 80, 14);
    app.see("nonexistent");
    app.keys("/settings\r");
    app.see("default_agent");
    app.keys(UP);
    app.see("cloud sync");
    app.see("enter turn on");
    app.keys(UP);
    app.keys("\r");
    app.see("Saved rewrite_tool_names = off");
    app.keys(CTRL_C);
    app.keys(CTRL_C);
    assert!(app.ended());
}

#[test]
fn keys_for_the_settings_never_reach_a_question_or_a_message() {
    let mut app = App::mock(json!({"turns": [{"match": "", "steps": [
        {"sleep_ms": 1000},
        {"permission": {
            "tool_call": {"toolCallId": "t", "title": "Wipe the disk", "kind": "execute"},
            "options": [{"optionId": "yes", "name": "Yes", "kind": "allow_once"},
                        {"optionId": "no", "name": "No", "kind": "reject_once"}],
            "on": {"yes": [{"text": "WIPED"}], "no": [{"text": "kept"}]}
        }}
    ]}]}));
    app.send("go");
    app.see("Working…");
    app.keys("/settings\r");
    app.see("default_agent");
    app.keys(DOWN);
    app.keys("\r");
    for _ in 0..25 {
        app.keys("s");
        std::thread::sleep(Duration::from_millis(60));
    }
    app.question("Wipe the disk");
    app.keys("2");
    app.see("enter save");
    app.keys(ESC);
    app.see("enter edit");
    app.keys(ESC);
    app.see("kept");
    app.until("an empty composer", |s| cursor_row(s) == "❯");
}

#[test]
fn settings_server_change_drops_prior_sign_in_before_contacting_new_server() {
    let (address, requests) = server(vec![("/v1/me", json!({"user":"ignored"}))]);
    let mut app = App::mock(Value::Null);
    let path = configure(&app, "ws://127.0.0.1:1");
    let mut cfg = sub_wire::config::read_client_file(&path).expect("read");
    cfg.transcript.sync = true;
    sub_wire::config::write_client(&path, &cfg).expect("write");
    app.send("/settings");
    app.see("default_agent");
    app.keys(&format!("\r\x15{address}\r"));
    app.see("Saved server");
    let cfg = sub_wire::config::read_client_file(&path).expect("read");
    assert_eq!(cfg.server, address);
    assert!(cfg.token.is_empty() && !cfg.transcript.sync);
    assert!(requests.lock().expect("lock").is_empty());
}

#[test]
fn settings_refused_api_key_preserves_the_previous_sign_in() {
    let (address, requests) = server(vec![("/v1/me", json!("refused sub_k_new_test_key"))]);
    let mut app = App::mock(Value::Null);
    let file = configure(&app, &address);
    let before = std::fs::read(&file).expect("read");
    app.send("/settings");
    app.see("default_agent");
    app.keys(DOWN);
    app.keys("\rsub_k_new_test_key\r");
    app.see("refused");
    assert!(!app.text().contains("sub_k_new_test_key"));
    assert_eq!(std::fs::read(&file).expect("read"), before);
    assert_eq!(requests.lock().expect("lock").len(), 1);
}

#[test]
fn settings_rotated_key_only_saves_after_verification_and_resets_cloud_sync() {
    let (address, requests) = server(vec![("/v1/me", json!({"user":"new-user"}))]);
    let mut app = App::mock(Value::Null);
    let path = configure(&app, &address);
    let mut cfg = sub_wire::config::read_client_file(&path).expect("read");
    cfg.transcript.sync = true;
    sub_wire::config::write_client(&path, &cfg).expect("save");
    app.send("/settings");
    app.see("default_agent");
    app.keys(DOWN);
    app.keys("\rsub_k_new_key\r");
    app.see("signed in");
    let after = sub_wire::config::read_client_file(&path).expect("read");
    assert_eq!(after.token.expose(), "sub_k_new_key");
    assert!(!after.transcript.sync);
    let sent = requests.lock().expect("lock");
    assert_eq!(sent.len(), 1);
    assert!(
        sent[0]
            .to_lowercase()
            .contains("authorization: bearer sub_k_new_key")
    );
}

/// The token field takes the portal's login string too: server, key and
/// sync state in one paste, the string never on the screen.
#[test]
fn settings_sign_in_with_a_pasted_login_string() {
    let (address, requests) = server(vec![("/v1/me", json!({"user":"ann","sync":true}))]);
    let login = sub_wire::login::Login {
        server: address.clone(),
        key: sub_wire::Secret::new("sub_k_pasted"),
    };
    let text = login.to_text().expect("text");
    let mut app = App::mock(Value::Null);
    let file = configure(&app, "ws://127.0.0.1:1");
    app.send("/settings");
    app.see("default_agent");
    app.keys(DOWN);
    app.keys(&format!("\r\x1b[200~{}\x1b[201~", text.expose()));
    app.see("•••••••");
    assert!(!app.text().contains("sublogin_ey"), "{}", app.text());
    app.keys("\r");
    app.see("signed in to");
    let saved = sub_wire::config::read_client_file(&file).expect("read");
    assert_eq!((saved.server, saved.token), (address, login.key));
    assert!(saved.transcript.sync);
    assert_eq!(requests.lock().expect("lock").len(), 1);
}

#[test]
fn settings_never_sends_sync_password_for_an_overridden_sign_in() {
    let (address, requests) = server(vec![("/v1/sync", json!({"sync": true}))]);
    let dir = tempfile::tempdir().expect("dir");
    let mut app = App::mock_in(
        dir,
        Value::Null,
        &[("SUB2AGENT_TOKEN", "sub_k_override".into())],
    );
    let file = configure(&app, &address);
    let before = std::fs::read(&file).expect("read");
    app.send("/settings");
    app.see("default_agent");
    app.keys(UP);
    app.see("enter turn on");
    app.keys("\rprivate-password\r");
    app.see("Not changed: remove server and token overrides");
    assert!(requests.lock().expect("lock").is_empty());
    assert_eq!(before, std::fs::read(&file).expect("read"));
}

/// Hold the loopback response until after an independent change to config.toml
/// or the user closing the settings page. No timing assumptions about the UI.
fn pending_settings_request(
    app: &mut App,
    sync: bool,
) -> (std::path::PathBuf, std::net::TcpStream) {
    use std::io::{BufRead, BufReader};
    let listener = TcpListener::bind("127.0.0.1:0").expect("bind");
    let address = format!("ws://{}", listener.local_addr().expect("loopback"));
    let file = configure(app, &address);
    app.send("/settings");
    app.see("default_agent");
    app.keys(if sync { UP } else { DOWN });
    app.keys("\rsub_k_changed\r");
    let (accepted, rx) = std::sync::mpsc::channel();
    std::thread::spawn(move || {
        let (stream, _) = listener.accept().expect("request");
        let mut input = BufReader::new(stream);
        let mut head = String::new();
        let mut size = 0;
        loop {
            let mut line = String::new();
            let count = input.read_line(&mut line).expect("head");
            assert_ne!(count, 0);
            if line == "\r\n" {
                break;
            }
            if let Some(length) = line.to_lowercase().strip_prefix("content-length:") {
                size = length.trim().parse().expect("length");
            }
            head.push_str(&line);
        }
        input.read_exact(&mut vec![0; size]).expect("body");
        assert!(head.contains(if sync { "/v1/sync" } else { "/v1/me" }));
        accepted.send(input.into_inner()).expect("socket");
    });
    (
        file,
        rx.recv_timeout(Duration::from_secs(5))
            .expect("pending verification"),
    )
}

fn answer_settings(mut socket: std::net::TcpStream, body: Value) {
    let body = body.to_string();
    write!(
        socket,
        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
        body.len()
    )
    .expect("answer");
}

#[test]
fn settings_declines_cloud_sync_if_the_account_changed_during_sign_in() {
    let mut app = App::mock(Value::Null);
    let (file, socket) = pending_settings_request(&mut app, true);
    configure(&app, "ws://127.0.0.1:1");
    let current = std::fs::read(&file).expect("read");
    answer_settings(socket, json!({"sync": true}));
    app.see("sign-in changed");
    assert_eq!(std::fs::read(file).expect("read"), current);
}

#[test]
fn settings_does_not_pair_a_new_key_with_a_different_server_during_verification() {
    let mut app = App::mock(Value::Null);
    let (file, socket) = pending_settings_request(&mut app, false);
    configure(&app, "ws://127.0.0.1:1");
    let current = std::fs::read(&file).expect("read");
    answer_settings(socket, json!({"user":"old-endpoint"}));
    app.see("sign-in changed");
    assert_eq!(std::fs::read(file).expect("read"), current);
}

#[test]
fn settings_closing_during_verification_cancels_the_key_change() {
    let mut app = App::mock(Value::Null);
    let (file, socket) = pending_settings_request(&mut app, false);
    app.keys(ESC);
    app.see("for shortcuts");
    answer_settings(socket, json!({"user":"prior-login"}));
    app.send("/settings");
    app.see("default_agent");
    app.keys(ESC);
    app.send("/exit");
    assert!(app.ended());
    let cfg = sub_wire::config::read_client_file(&file).expect("read");
    assert_eq!(cfg.token.expose(), "sub_k_test");
}

#[test]
fn settings_preserves_other_edits_while_a_new_key_is_verified() {
    let mut app = App::mock(Value::Null);
    let (file, socket) = pending_settings_request(&mut app, false);
    let mut config = sub_wire::config::read_client_file(&file).expect("read");
    assert_eq!(config.token.expose(), "sub_k_test");
    config.default_agent = "codex".into();
    sub_wire::config::write_client(&file, &config).expect("unrelated edit");
    answer_settings(socket, json!({"user":"new-login"}));
    app.see("signed in");
    let after = sub_wire::config::read_client_file(&file).expect("read");
    assert_eq!(after.default_agent, "codex");
    assert_eq!(after.token.expose(), "sub_k_changed");
}

#[test]
fn settings_empty_token_input_keeps_the_key_until_explicit_sign_out() {
    let mut app = App::mock(Value::Null);
    let file = configure(&app, "ws://127.0.0.1:1");
    let before = std::fs::read(&file).expect("read");
    app.send("/settings");
    app.see("default_agent");
    app.keys(DOWN);
    app.keys("\r");
    app.see("enter save");
    app.keys("\r");
    app.see("x sign out");
    assert_eq!(std::fs::read(&file).expect("read"), before);
    app.keys("x");
    app.see("Saved token = (not set)");
    let after = sub_wire::config::read_client_file(&file).expect("read");
    assert!(after.token.is_empty());
}

#[test]
fn herdr_recognizes_sub_and_approval() {
    let mut app = App::mock_in(
        tempfile::tempdir().expect("dir"),
        Value::Null,
        &[("HC_TERMINAL_ID", "t1".into())],
    );
    app.send("edit it");
    app.question("Do you want to make this change?");
    app.keys(DOWN);
    app.see("❯ 1. Allow once");
    app.keys("\r");
    app.see("Applied the edit");
    app.wait_for_report("state=done:app=sub2agent");
    assert_eq!(
        app.seen(|s| s.reports.clone()),
        ["idle", "working", "blocked", "working", "done"]
            .map(|state| format!("state={state}:app=sub2agent"))
    );
}
