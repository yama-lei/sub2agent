//! Reading, selecting and copying.

use std::os::unix::fs::PermissionsExt;

use serde_json::{Value, json};

use crate::harness::{App, Setup};
use crate::{DOWN, ESC, PAGE_UP};

const CTRL_O: &str = "\x0f";
const CTRL_T: &str = "\x14";

fn reply(text: &str) -> Value {
    json!({"turns": [{"match": "", "steps": [{"text": text}]}]})
}

/// Stand-ins for the clipboard tool and the browser of Linux and macOS,
/// which write down what they were given. Without the ones of macOS the
/// tests opened Safari there and replaced the real clipboard.
fn desktop(scenario: Value) -> (App, tempfile::TempDir) {
    let dir = tempfile::tempdir().expect("dir");
    let bin = dir.path().join("bin");
    std::fs::create_dir(&bin).expect("bin");
    let out = dir.path().display().to_string();
    let copy =
        format!("#!/bin/sh\ncat > '{out}/copied.tmp' && mv '{out}/copied.tmp' '{out}/copied'\n");
    let open = format!(
        "#!/bin/sh\nprintf %s \"$1\" > '{out}/opened.tmp' && mv '{out}/opened.tmp' '{out}/opened'\n"
    );
    for (name, script) in [
        ("wl-copy", &copy),
        ("pbcopy", &copy),
        ("xdg-open", &open),
        ("open", &open),
    ] {
        let path = bin.join(name);
        std::fs::write(&path, script).expect("script");
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o755)).expect("mode");
    }
    let path = format!(
        "{}:{}",
        bin.display(),
        crate::harness::path_without_agents().to_string_lossy()
    );
    let mut setup = Setup::new(scenario);
    setup.env = vec![
        ("PATH".to_string(), path),
        ("WAYLAND_DISPLAY".to_string(), "test".to_string()),
    ];
    let keep = tempfile::tempdir().expect("dir");
    let app = setup.start_in(dir);
    (app, keep)
}

fn written(app: &App, name: &str) -> String {
    let path = app.dir.path().join(name);
    app.until(&format!("{name} to be written"), |_| path.exists());
    std::fs::read_to_string(path).expect("read")
}

/// Screen position (1-based, as the mouse reports it) of `text`.
fn place(app: &App, text: &str) -> (usize, usize) {
    app.with(|s| {
        let lines: Vec<_> = s.contents().lines().map(str::to_string).collect();
        let Some(row) = lines.iter().position(|l| l.contains(text)) else {
            panic!("no {text:?} in\n{}", lines.join("\n"));
        };
        let byte = lines[row].find(text).expect("text");
        (lines[row][..byte].chars().count() + 1, row + 1)
    })
}

#[test]
fn dragging_copies_what_is_selected() {
    let (mut app, _keep) = desktop(Value::Null);
    app.send("hello wide world");
    app.see("You said: hello wide world");
    let (x, y) = place(&app, "said: hello");
    let end = x + "said: hello wide".chars().count() - 1;
    app.keys(&format!(
        "\x1b[<0;{x};{y}M\x1b[<32;{};{y}M\x1b[<32;{end};{y}M\x1b[<0;{end};{y}m",
        x + 3
    ));
    app.see("Copied 16 characters");
    assert_eq!(written(&app, "copied"), "said: hello wide");
}

#[test]
fn a_double_click_copies_a_word() {
    let (mut app, _keep) = desktop(Value::Null);
    app.send("pick wonderful words");
    app.see("You said: pick wonderful words");
    let (x, y) = place(&app, "wonderful words");
    let click = format!("\x1b[<0;{};{y}M\x1b[<0;{};{y}m", x + 2, x + 2);
    app.keys(&click.repeat(2));
    app.see("Copied 9 characters");
    assert_eq!(written(&app, "copied"), "wonderful");
}

#[test]
fn a_ctrl_click_opens_only_web_links() {
    let (mut app, _keep) = desktop(reply(
        "See https://example.com/docs?a=1, or file:///etc/passwd.",
    ));
    app.send("where?");
    app.see("passwd.");
    let (x, y) = place(&app, "file:///etc");
    app.keys(&format!("\x1b[<16;{x};{y}M\x1b[<16;{x};{y}m"));
    let (x, y) = place(&app, "example.com");
    app.keys(&format!("\x1b[<16;{x};{y}M\x1b[<16;{x};{y}m"));
    assert_eq!(written(&app, "opened"), "https://example.com/docs?a=1");
}

#[test]
fn copy_offers_the_code_of_a_reply() {
    let (mut app, _keep) = desktop(reply("Run this:\n\n```sh\nmake check\n```\n\nThen this."));
    app.send("how?");
    app.see("Then this.");
    app.keys("/copy\r");
    app.see("The whole reply");
    app.see("make check");
    app.keys(DOWN);
    app.keys("\r");
    app.see("Copied 11 characters");
    assert_eq!(written(&app, "copied"), "make check\n");
    app.keys("/copy 9\r");
    app.see("There is no such reply");
}

#[test]
fn export_saves_markdown_and_never_overwrites() {
    let mut app = App::mock(Value::Null);
    app.send("keep this");
    app.see("You said: keep this");
    app.keys("/export notes.md\r");
    app.see("Saved");
    let text = std::fs::read_to_string(app.dir.path().join("notes.md")).expect("file");
    assert!(text.contains("## You\n\nkeep this"), "{text}");
    assert!(text.contains("You said: keep this"), "{text}");
    app.keys("/export notes.md\r");
    app.see("Not saved");
    app.keys("/export\r");
    app.see("Copy to the clipboard");
    app.see("Save as conversation-");
    app.keys(ESC);
    app.gone("Copy to the clipboard");
}

#[test]
fn ctrl_c_in_the_transcript_preserves_the_hidden_draft() {
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    app.keys("draft for later");
    app.keys(CTRL_O);
    app.see("Transcript · / search");
    app.keys(crate::CTRL_C);
    app.until("the original draft", |s| {
        crate::harness::cursor_row(s) == "❯ draft for later"
    });
    assert!(!app.text().contains("again to exit"));
}

#[test]
fn transcript_search_paste_never_goes_into_the_hidden_draft() {
    let mut app = App::mock(reply("needle"));
    app.send("look for this");
    app.see("needle");
    app.keys("keep me");
    app.keys(CTRL_O);
    app.see("Transcript · / search");
    app.keys("\x1b[200~ignored\x1b[201~");
    app.keys("/\x1b[200~needle\x1b[201~\r");
    app.see("\"needle\" · n next");
    app.keys("q");
    app.until("the unchanged draft", |s| {
        crate::harness::cursor_row(s) == "❯ keep me"
    });
}

#[test]
fn transcript_jumps_to_the_actual_prompt_without_a_stale_sticky_row() {
    let mut app = App::mock(reply("short reply"));
    for prompt in ["first question", "second question", "third question"] {
        app.send(prompt);
        app.until("the response", |s| {
            s.contents()
                .split_once(prompt)
                .is_some_and(|(_, rest)| rest.contains("short reply"))
        });
    }
    app.keys(CTRL_O);
    app.see("Transcript · / search");
    let first_row = |app: &App, prompt: &str| {
        app.until(prompt, |s| {
            s.contents()
                .lines()
                .next()
                .is_some_and(|line| line.contains(prompt))
        });
    };
    app.keys("{");
    first_row(&app, "third question");
    app.keys("{{");
    first_row(&app, "first question");
    app.keys("}");
    first_row(&app, "second question");
    app.keys("?");
    app.see("Transcript shortcuts");
    app.see("previous / next prompt");
    app.keys(ESC);
    app.see("Transcript · / search");
    first_row(&app, "second question");
    app.keys("G");
    app.see("first question");
    app.keys("q");
    app.see("for shortcuts");
}

#[test]
fn the_transcript_mode_searches_and_goes_back() {
    let mut app = App::mock(Value::Null);
    for word in [
        "alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf",
    ] {
        app.send(word);
        app.see(&format!("You said: {word}"));
    }
    app.keys(CTRL_O);
    app.see("Transcript · / search");
    app.keys("/bravo\r");
    app.see("\"bravo\" · n next");
    app.until("the match on top", |s| {
        s.contents()
            .lines()
            .nth(1)
            .is_some_and(|l| l.contains("bravo"))
    });
    app.keys("n");
    app.until("the answer next", |s| {
        s.contents()
            .lines()
            .nth(1)
            .is_some_and(|l| l.contains("The user said \"bravo\""))
    });
    app.keys("n");
    app.until("the reply next", |s| {
        s.contents()
            .lines()
            .nth(1)
            .is_some_and(|l| l.contains("You said: bravo"))
    });
    // From the last match back to the first.
    app.keys("n");
    app.until("the first match again", |s| {
        s.contents()
            .lines()
            .nth(1)
            .is_some_and(|l| l.contains("❯ bravo"))
    });
    app.keys("/zulu\r");
    app.see("Not found: \"zulu\"");
    app.keys("q");
    app.see("for shortcuts");
}

#[test]
fn the_prompt_stays_on_top_and_new_messages_are_counted() {
    let long: String = (1..=40).map(|n| format!("line {n}\n\n")).collect();
    let mut app = App::mock(json!({"turns": [{"match": "", "steps": [
        {"text": long},
        {"sleep_ms": 1500},
        {"update": {"sessionUpdate": "tool_call", "toolCallId": "t", "title": "Late tool",
                    "kind": "read", "status": "completed"}},
        {"update": {"sessionUpdate": "tool_call", "toolCallId": "u", "title": "Later tool",
                    "kind": "read", "status": "completed"}}
    ]}]}));
    app.send("long please");
    app.see("line 40");
    app.keys(PAGE_UP);
    app.until("the prompt on top", |s| {
        s.contents()
            .lines()
            .next()
            .is_some_and(|l| l.starts_with("❯ long please"))
    });
    app.see("2 new messages");
    app.gone("Late tool");
    // A click on the prompt goes to it.
    app.keys("\x1b[<0;3;1M\x1b[<0;3;1m");
    app.until("the prompt in its place", |s| {
        let lines: Vec<_> = s.contents().lines().map(str::to_string).collect();
        lines[0].starts_with("❯ long please") && lines[2].contains("line 1")
    });
}

#[test]
fn the_checklist_shows_while_the_agent_works_and_ctrl_t_hides_it() {
    let mut app = App::mock(json!({"turns": [{"match": "", "steps": [
        {"update": {"sessionUpdate": "plan", "entries": [
            {"content": "read the code", "priority": "high", "status": "completed"},
            {"content": "write the tests", "priority": "high", "status": "in_progress"},
            {"content": "fix it", "priority": "high", "status": "pending"}]}},
        {"text": "on it"},
        {"sleep_ms": 60000}
    ]}]}));
    app.send("plan");
    app.see("1/3 steps · Working…");
    app.see("└ ✓ read the code");
    app.see("  ● write the tests");
    app.see("  ○ fix it");
    app.keys(CTRL_T);
    app.gone("write the tests");
    app.see("1/3 steps · Working…");
    app.keys(CTRL_T);
    app.see("● write the tests");
    app.keys(ESC);
    app.gone("Working…");
    app.gone("write the tests");
    // The last one can still be looked at, and nobody works on it any more.
    app.see("1/3 done · stopped");
    app.keys(CTRL_T);
    app.see("○ write the tests");
    app.keys(CTRL_T);
    app.gone("write the tests");
}

#[test]
fn the_checklist_goes_away_when_every_step_is_over() {
    let plan = |status: &str| {
        json!({"update": {"sessionUpdate": "plan", "entries": [
            {"content": "write the tests", "priority": "high", "status": status}]}})
    };
    let mut app = App::mock(json!({"turns": [{"match": "", "steps": [
        plan("in_progress"), {"sleep_ms": 1000}, plan("completed"), {"sleep_ms": 60000}
    ]}]}));
    app.send("plan");
    app.see("└ ● write the tests");
    app.see("1/1 steps · Working…");
    app.gone("write the tests");
}

#[test]
fn a_click_answers_a_question() {
    let mut app = App::mock(json!({"turns": [{"match": "", "steps": [
        {"permission": {
            "tool_call": {"toolCallId": "t", "title": "Wipe the disk", "kind": "execute"},
            "options": [{"optionId": "yes", "name": "Yes", "kind": "allow_once"},
                        {"optionId": "no", "name": "No", "kind": "reject_once"}],
            "on": {"yes": [{"text": "WIPED"}], "no": [{"text": "kept"}]}
        }}
    ]}]}));
    app.send("go");
    app.question("Do you want to run this command?");
    let (x, y) = place(&app, "2. No");
    app.keys(&format!("\x1b[<0;{x};{y}M\x1b[<0;{x};{y}m"));
    app.see("kept");
}

#[test]
fn long_chinese_picker_search_keeps_the_caret_and_newest_characters_visible() {
    let mut app = App::sized(Value::Null, 26, 12);
    app.see("Type a message");
    app.keys("/theme\r");
    app.see("No colour");
    app.keys("这是一个长长的搜索字符串结束");
    app.see("Nothing matches");
    app.until("the end of the search beside the cursor", |s| {
        let row = crate::harness::cursor_row(s);
        let (_, column) = s.cursor_position();
        row.ends_with("结束") && column < 26
    });
    app.keys("\x01");
    app.until("the beginning of the search", |s| {
        crate::harness::cursor_row(s).contains("这是一个")
    });
}

#[test]
fn a_short_terminal_still_shows_which_theme_enter_selects() {
    let mut app = App::sized(Value::Null, 26, 5);
    app.see("Type a message");
    app.keys("/theme\r");
    app.see("❯ Dark");
    app.keys(DOWN);
    app.see("❯ Light");
}

#[test]
fn subagent_tools_fold_together_but_a_child_failure_remains_visible() {
    let mut app = App::mock(json!({"turns": [{"match": "", "steps": [
        {"update": {"sessionUpdate":"tool_call", "toolCallId":"agent", "title":"Check project",
            "kind":"other", "status":"in_progress", "_meta":{"claudeCode":{"toolName":"Agent"}}}},
        {"update": {"sessionUpdate":"tool_call", "toolCallId":"read", "title":"Read manifest",
            "kind":"read", "status":"completed", "_meta":{"claudeCode":{"parentToolUseId":"agent"}}}},
        {"update": {"sessionUpdate":"tool_call", "toolCallId":"run", "title":"Run tests",
            "kind":"execute", "status":"failed", "rawOutput":"Failed assertion",
            "_meta":{"claudeCode":{"parentToolUseId":"agent"}}}},
        {"update": {"sessionUpdate":"tool_call_update", "toolCallId":"agent", "status":"completed",
            "content":[{"type":"content","content":{"type":"text","text":"Project checked."}}]}},
        {"text":"All results are in."}
    ]}]}));
    app.send("go");
    app.see("All results are in.");
    app.see("Project checked.");
    app.see("2 tools · 1 failed");
    assert!(!app.text().contains("Read manifest"));
    app.keys(CTRL_O);
    app.see("Read manifest");
    app.see("Run tests");
    app.see("Failed assertion");
    app.keys("q");
    app.gone("Read manifest");
    app.see("2 tools · 1 failed");
}

#[test]
fn long_pinned_checklist_keeps_the_active_step_in_view() {
    let entries = (0..18)
        .map(|i| {
            let status = match i {
                0..=1 => "completed",
                2 => "in_progress",
                _ => "pending",
            };
            json!({"content": format!("step {i}."), "priority": "medium", "status": status})
        })
        .collect::<Vec<_>>();
    let mut app = App::sized(
        json!({"turns": [{"match": "", "steps": [
            {"update": {"sessionUpdate": "plan", "entries": entries}},
            {"text": "Starting."}
        ]}]}),
        80,
        20,
    );
    app.send("plan");
    app.see("Starting.");
    app.gone("Working");
    app.gone("step 2.");
    app.keys(CTRL_T);
    app.see("● step 2.");
    app.see("… 1 earlier");
    app.see("more");
    app.see("2/18 done");
    app.keys(CTRL_T);
    app.gone("step 2.");
}

#[test]
fn launcher_shows_local_workspace_and_ignores_clicks_beside_the_list() {
    let dir = tempfile::tempdir().expect("dir");
    let config = dir.path().join("config");
    std::fs::create_dir(&config).expect("config");
    let command = serde_json::to_string(&[crate::harness::mock_agent().display().to_string()])
        .expect("command");
    let text =
        format!("[[local.agents]]\nid = \"demo\"\nname = \"代码助手\"\ncommand = {command}\n");
    std::fs::write(config.join("config.toml"), text).expect("config");
    let mut setup = Setup::new(Value::Null);
    setup.columns = 124;
    setup.rows = 32;
    setup.env = vec![
        ("HOME".into(), dir.path().display().to_string()),
        (
            "XDG_RUNTIME_DIR".into(),
            dir.path().join("run").display().to_string(),
        ),
    ];
    let mut app = setup.start_bare(dir);
    app.see("◈ sub");
    app.see("Local workspace");
    app.see("代码助手");
    let (x, y) = place(&app, "代码助手");
    assert!(x > 10 && y < 20, "{}", app.text());
    app.keys(&format!("\x1b[<0;1;{y}M\x1b[<0;1;{y}m"));
    app.keys("代码");
    app.see("search: 代码");
    app.keys("\r");
    app.see("代码助手 · local");
    app.see("Mock Fast");
    app.see("◈ sub  /  代码助手");
    app.send("/exit");
    assert!(app.ended());
    let out = std::process::Command::new(env!("CARGO_BIN_EXE_sub-next"))
        .args(["host", "stop", "--config"])
        .arg(app.dir.path().join("config/config.toml"))
        .env("HOME", app.dir.path())
        .env("XDG_RUNTIME_DIR", app.dir.path().join("run"))
        .output()
        .expect("host stop");
    assert!(out.status.success(), "{out:?}");
}

#[test]
fn compact_footer_keeps_the_mode_model_and_context_in_view() {
    let mut app = App::sized(
        json!({"turns": [{"match": "", "steps": [
            {"usage": {"used": 75, "size": 100}},
            {"text": "Finished."}
        ]}]}),
        34,
        12,
    );
    app.see("Type a message");
    app.keys("test\r");
    app.see("Finished.");
    app.gone("Working");
    app.until("the model beside the mode and context", |s| {
        let text = s.contents();
        let last = text.lines().last().unwrap_or_default();
        last.contains("Mock Fast") && last.contains("Default") && last.contains("75%")
    });
}

#[test]
fn a_very_long_mode_name_does_not_overflow_the_footer() {
    let mut app = App::mock(json!({"modes": {"currentModeId":"a", "availableModes":[
        {"id":"a", "name":"试".repeat(33000)}, {"id":"b", "name":"B"}
    ]}}));
    app.see("Mock Fast");
    app.keys("ok\r");
    app.see("You said: ok");
}

#[test]
fn a_dialog_too_small_to_read_cannot_be_approved() {
    let mut app = App::mock(Value::Null);
    app.send("edit it");
    app.question("1. Allow once");
    app.resize(40, 4);
    app.see("Resize to review");
    app.gone("1. Allow once");
    app.keys("1");
    std::thread::sleep(std::time::Duration::from_millis(150));
    app.resize(80, 30);
    app.question("1. Allow once");
    app.keys("3");
    app.gone("1. Allow once");
    app.gone("Working");
    assert!(!app.text().contains("Applied the edit"), "{}", app.text());
}

#[test]
fn numbered_answers_only_work_when_the_option_is_visible() {
    let options = (1..=9)
        .map(|i| {
            json!({
                "optionId": i.to_string(), "name": format!("Choice {i}"), "kind": "allow_once"
            })
        })
        .collect::<Vec<_>>();
    let mut app = App::sized(
        json!({"turns": [{"match": "", "steps": [
            {"permission": {
                "tool_call": {"toolCallId":"t", "title":"Read file", "kind":"read"},
                "options":options, "on":{"9":[{"text":"Ninth answer"}]}
            }}
        ]}]}),
        48,
        10,
    );
    app.see("Mock Fast");
    app.keys("go\r");
    app.question("1. Choice 1");
    assert!(!app.text().contains("Choice 9"));
    app.keys("9");
    app.keys("\x1b[A");
    app.see("❯ 9. Choice 9");
    app.keys("\r");
    app.see("Ninth answer");
}

#[test]
fn a_wrapped_option_is_still_clickable_as_one_answer() {
    // The continuation begins with what looks like the second number.
    // Clicks must use the layout, not parse a number out of agent text.
    let label = format!("{} 2. more detail", "x".repeat(32));
    let mut app = App::sized(
        json!({"turns": [{"match": "", "steps": [
            {"permission": {
                "tool_call": {"toolCallId":"t","title":"Read file","kind":"read"},
                "options":[{"optionId":"no","name":label,"kind":"reject_once"},
                           {"optionId":"yes","name":"Allow","kind":"allow_once"}],
                "on":{"no":[{"text":"Refused"}], "yes":[{"text":"Allowed"}]}
            }}
        ]}]}),
        40,
        22,
    );
    app.see("Mock Fast");
    app.keys("go\r");
    app.question("2. more detail");
    let (x, y) = place(&app, "2. more detail");
    app.keys(&format!("\x1b[<0;{x};{y}M\x1b[<0;{x};{y}m"));
    app.see("Refused");
}

#[test]
fn a_resize_requires_a_fresh_view_before_answering() {
    let mut app = App::mock(Value::Null);
    app.send("edit it");
    app.question("1. Allow once");
    app.resize(72, 20);
    // Numbered choices and mouse hitboxes may be on different rows now.
    app.see("one moment");
    app.keys("1");
    app.question("1. Allow once");
    app.keys("3");
    app.gone("1. Allow once");
    app.gone("Working");
    assert!(!app.text().contains("Applied the edit"), "{}", app.text());
}

#[test]
fn reflowing_a_form_never_sends_its_keys_to_the_draft() {
    let mut app = App::mock(Value::Null);
    app.send("ask");
    app.question("The agent asks");
    app.resize(72, 20);
    app.see("one moment");
    app.keys("name\x1b[200~field-value\x1b[201~");
    app.question("The agent asks");
    app.keys(ESC);
    app.gone("The agent asks");
    app.gone("Working");
    assert_eq!(app.with(crate::harness::cursor_row), "❯");
}
