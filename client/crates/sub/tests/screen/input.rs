//! What the user types beyond plain text: shell mode, history, pastes,
//! images, the stash, the editor and the keys around them.

use std::os::unix::fs::PermissionsExt;

use serde_json::{Value, json};

use crate::harness::{App, assert_ends, cursor_row};

const ESC: &str = "\x1b";
const UP: &str = "\x1b[A";
const CTRL_C: &str = "\x03";
const CTRL_S: &str = "\x13";
const CTRL_U: &str = "\x15";
const CTRL_W: &str = "\x17";
const CTRL_Y: &str = "\x19";
const ALT_Y: &str = "\x1by";

fn paste(text: &str) -> String {
    format!("\x1b[200~{text}\x1b[201~")
}

#[test]
fn a_command_runs_here_and_its_output_goes_with_the_next_message() {
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    app.keys("!");
    app.see("Run a command in this folder");
    // The output's colours and title are never executed.
    app.keys("printf 'in \\033]0;title\\007%s\\033[31m\\n' \"$(basename \"$PWD\")\"\r");
    let folder = app
        .dir
        .path()
        .file_name()
        .expect("name")
        .to_string_lossy()
        .to_string();
    app.see(&format!("in {folder}"));
    app.see("enter sends it now");
    assert!(!app.text().contains("You said"));
    app.send("what was it");
    app.see("You said: I ran this command myself");
    app.see("what was it");
    app.until("the shell mode is left", |s| cursor_row(s).starts_with("❯"));
}

#[test]
fn escape_stops_a_command_with_its_children() {
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    app.keys("!sh -c 'sleep 100 & echo $! > child.pid; wait'\r");
    app.see("Running command…");
    let pid = app.dir.path().join("child.pid");
    app.until("the child", |_| pid.exists());
    let child: u32 = std::fs::read_to_string(&pid)
        .expect("pid")
        .trim()
        .parse()
        .expect("number");
    app.keys(ESC);
    app.see("Stopped");
    assert_ends(child);
    app.gone("Running command…");
}

#[test]
fn backspace_on_an_empty_command_leaves_shell_mode() {
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    app.keys("!");
    app.see("Run a command in this folder");
    app.keys("\x7f");
    app.gone("Run a command in this folder");
    app.keys(&paste("!echo pasted"));
    app.see("! echo pasted");
}

#[test]
fn the_history_survives_a_restart_and_only_its_owner_reads_it() {
    let mut app = App::mock(Value::Null);
    app.send("first message");
    app.see("You said: first message");
    app.keys(CTRL_C);
    app.keys(CTRL_C);
    assert!(app.ended());
    let dir = app.take_dir();
    let file = dir.path().join("config/tui/history.jsonl");
    let mode = std::fs::metadata(&file)
        .expect("history")
        .permissions()
        .mode();
    assert_eq!(mode & 0o777, 0o600);

    let mut app = App::mock_in(dir, Value::Null, &[]);
    app.see("for shortcuts");
    app.keys(UP);
    app.until("the earlier message", |s| {
        cursor_row(s) == "❯ first message"
    });
}

#[test]
fn a_long_paste_is_a_placeholder_and_goes_out_whole() {
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    app.keys("see ");
    app.keys(&paste("one\ntwo\nthree\nfour\nfive"));
    app.see("❯ see [Pasted text #1 +4 lines]");
    // Deleting into it deletes it whole.
    app.keys("\x7f");
    app.until("no placeholder", |s| cursor_row(s) == "❯ see");
    app.keys(&paste("one\ntwo\nthree\nfour\nfive"));
    app.keys("\r");
    app.see("You said: see one");
    app.see("five");
}

#[test]
fn invisible_characters_are_removed_with_a_note() {
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    app.keys(&paste("a\u{200b}b\u{202e}c"));
    app.see("Removed 2 invisible characters");
    app.until("the clean text", |s| cursor_row(s) == "❯ abc");
}

#[test]
fn the_stash_keeps_a_draft_until_the_next_message_is_sent() {
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    app.keys("half a thought");
    app.keys(CTRL_S);
    app.see("Stashed");
    app.until("an empty prompt", |s| !cursor_row(s).contains("half"));
    app.keys("quick question\r");
    app.see("You said: quick question");
    app.until("the stash back", |s| cursor_row(s) == "❯ half a thought");
}

#[test]
fn the_editor_changes_the_draft_and_gives_the_screen_back() {
    let dir = tempfile::tempdir().expect("dir");
    // Not `sed -i`, which takes other arguments on macOS.
    let editor = "perl -pi -e s/draft/edited/".to_string();
    let mut app = App::mock_in(dir, Value::Null, &[("VISUAL", editor)]);
    app.see("for shortcuts");
    app.keys("my draft");
    app.keys("\x07");
    app.until("the edited draft", |s| cursor_row(s) == "❯ my edited");
    app.until("the full screen", |s| {
        s.alternate_screen() && s.bracketed_paste()
    });
    app.keys("\r");
    app.see("You said: my edited");
}

// The PTY child here is bash. Killing it while the resumed job is in
// front can leave a stopped orphan and its agent behind.
fn exit_job_and_shell(mut app: App) {
    app.send("/exit");
    app.until("the shell after sub has exited", |s| {
        !s.alternate_screen() && cursor_row(s).ends_with("shell$")
    });
    app.keys("exit 0\r");
    assert!(app.ended());
}

#[test]
fn ctrl_z_suspends_and_fg_comes_back() {
    let mut app = App::in_shell();
    app.see("for shortcuts");
    app.keys("kept draft");
    app.keys("\x1a");
    app.see("Stopped");
    app.until("the shell", |s| !s.alternate_screen());
    app.keys("fg\r");
    app.until("the draft", |s| {
        s.alternate_screen() && cursor_row(s) == "❯ kept draft"
    });
    app.keys("\r");
    app.see("You said: kept draft");
    exit_job_and_shell(app);
}

#[test]
fn a_burst_of_keys_never_loses_the_first_key_of_the_next_batch() {
    let mut app = App::sized(Value::Null, 600, 30);
    app.see("for shortcuts");
    // Cross two 256-event input batches in one PTY write.
    let prompt = format!("{}A{}B", "x".repeat(256), "y".repeat(255));
    app.keys(&format!("{prompt}\r"));
    app.until("both boundary characters in the answer", |s| {
        s.contents()
            .replace('\n', "")
            .contains(&format!("You said: {prompt}"))
    });
}

#[test]
fn ctrl_z_and_fg_repeatedly_resume_without_needing_an_extra_key() {
    let mut app = App::in_shell();
    app.see("for shortcuts");
    app.keys("still here");
    // No input while the UI is giving the terminal back. A leftover
    // crossterm reader must not block the redraw until someone types.
    for _ in 0..36 {
        app.keys("\x1a");
        app.until("the shell prompt", |s| {
            !s.alternate_screen() && cursor_row(s).ends_with("shell$")
        });
        app.keys("fg\r");
        app.until("the resumed draft before the next key", |s| {
            s.alternate_screen() && cursor_row(s) == "❯ still here"
        });
    }
    app.keys("\r");
    app.see("You said: still here");
    exit_job_and_shell(app);
}

#[test]
fn kills_join_and_alt_y_goes_back_through_them() {
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    app.keys("alpha beta");
    app.keys(CTRL_W);
    app.until("one word", |s| cursor_row(s) == "❯ alpha");
    app.keys("x\x7f");
    app.keys(CTRL_U);
    app.until("nothing", |s| !cursor_row(s).contains("alpha"));
    app.keys(CTRL_Y);
    app.until("the newest kill", |s| cursor_row(s) == "❯ alpha");
    app.keys(ALT_Y);
    app.until("the older kill", |s| cursor_row(s) == "❯ beta");
}

#[test]
fn ctrl_d_deletes_forward_and_quits_only_when_pressed_twice_on_nothing() {
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    app.keys("ab\x1b[D\x04");
    app.until("one letter", |s| cursor_row(s) == "❯ a");
    app.keys(CTRL_U);
    app.keys("\x04");
    app.see("again to exit");
    app.keys("\x04");
    assert!(app.ended());
}

#[test]
fn alt_p_chooses_a_model_without_losing_the_draft() {
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    app.keys("my draft");
    app.keys("\x1bp");
    app.see("mock-smart");
    app.keys(ESC);
    app.until("the draft", |s| cursor_row(s) == "❯ my draft");
}

#[test]
fn send_now_interrupts_the_turn_with_the_queue_and_the_draft() {
    let mut app = App::mock(Value::Null);
    app.send("slow");
    app.see("Working…");
    app.keys("queued one\r");
    app.see("queued");
    app.keys("right now");
    app.keys("\x18\x13");
    app.see("Interrupted.");
    app.see("You said: queued one");
    app.see("right now");
}

/// A fake clipboard tool that hands out a tiny PNG.
fn clipboard(dir: &std::path::Path) -> String {
    let bin = dir.join("bin");
    std::fs::create_dir(&bin).expect("bin");
    let tool = bin.join("wl-paste");
    std::fs::write(&tool, "#!/bin/sh\nprintf '\\211PNG\\r\\n\\032\\n0000'\n").expect("tool");
    std::fs::set_permissions(&tool, std::fs::Permissions::from_mode(0o755)).expect("mode");
    format!(
        "{}:{}",
        bin.display(),
        crate::harness::path_without_agents().to_string_lossy()
    )
}

#[test]
fn a_pasted_image_goes_out_as_an_image() {
    let dir = tempfile::tempdir().expect("dir");
    let path = clipboard(dir.path());
    std::fs::write(dir.path().join("shot.png"), b"\x89PNG\r\n\x1a\n0000").expect("png");
    let env = [("PATH", path), ("WAYLAND_DISPLAY", "test".to_string())];
    let mut app = App::mock_in(dir, Value::Null, &env);
    app.see("for shortcuts");
    app.keys("look ");
    // Images wait for the agent's capabilities.
    app.see("Mock Fast");
    // macOS reads its clipboard by absolute path, without a stand-in.
    if cfg!(target_os = "macos") {
        app.keys(&paste("shot.png"));
    } else {
        app.keys("\x16");
    }
    app.see("❯ look [Image #1]");
    app.keys(&paste("shot.png"));
    app.see("[Image #2]");
    app.keys("\r");
    app.see("You said: look [Image #1] [Image #2]");
    app.see("[image/png image]");
}

#[test]
fn an_agent_without_images_says_so() {
    let dir = tempfile::tempdir().expect("dir");
    let path = clipboard(dir.path());
    let env = [("PATH", path), ("WAYLAND_DISPLAY", "test".to_string())];
    let scenario = json!({"capabilities": {"image": false}});
    let mut app = App::mock_in(dir, scenario, &env);
    app.see("Mock Fast");
    app.keys("\x16");
    app.see("does not take images");
}

#[test]
fn an_image_pasted_while_the_agent_starts_is_not_refused_as_unsupported() {
    let agent = crate::harness::mock_agent().display().to_string();
    let command = ["sh", "-c", r#"sleep 3; exec "$0""#, &agent].map(str::to_string);
    let mut app = App::start(tempfile::tempdir().expect("dir"), &command, 80, 24);
    app.see("for shortcuts");
    app.keys("\x16");
    app.see("once the agent has started");
    assert!(!app.text().contains("does not take images"));
}

#[test]
fn at_completes_paths_that_git_does_not_ignore() {
    let dir = tempfile::tempdir().expect("dir");
    let root = dir.path();
    std::fs::create_dir_all(root.join("src/deep dir")).expect("dirs");
    std::fs::create_dir_all(root.join("build")).expect("dirs");
    std::fs::write(root.join("src/main.rs"), "").expect("file");
    std::fs::write(root.join("src/deep dir/inner.rs"), "").expect("file");
    std::fs::write(root.join("build/main.o"), "").expect("file");
    std::fs::write(root.join(".gitignore"), "build/\n").expect("ignore");
    let mut app = App::mock_in(dir, Value::Null, &[]);
    app.see("for shortcuts");
    app.keys("read @mai");
    app.see("src/main.rs");
    assert!(!app.text().contains("main.o"), "{}", app.text());
    app.keys("\r");
    app.until("the mention", |s| cursor_row(s) == "❯ read @src/main.rs");
    // A folder opens with Tab; a name with a space is quoted.
    app.keys("and @deep");
    app.see("src/deep dir/");
    app.keys("\t");
    app.until("the folder", |s| {
        cursor_row(s).ends_with("@\"src/deep dir/")
    });
    app.see("src/deep dir/inner.rs");
    app.keys("\r");
    app.until("the file", |s| {
        cursor_row(s).ends_with("@\"src/deep dir/inner.rs\"")
    });
    app.keys("\r");
    app.see("You said: read @src/main.rs and @\"src/deep dir/inner.rs\"");
}

#[test]
fn a_command_mid_prompt_is_offered_but_enter_still_sends() {
    let mut app = App::mock(Value::Null);
    app.see("Mock Fast");
    app.keys("please /ec");
    app.see("Echo the given text");
    app.keys("\t");
    app.until("the command", |s| cursor_row(s) == "❯ please /echo");
    app.keys("x /he");
    app.see("List the demo keywords");
    app.keys("\r");
    app.see("You said: please /echo x /he");
}

#[test]
fn shell_mode_completes_paths_and_earlier_commands() {
    let dir = tempfile::tempdir().expect("dir");
    std::fs::create_dir(dir.path().join("notes")).expect("dir");
    std::fs::write(dir.path().join("notes/todo list.txt"), "milk\n").expect("file");
    let mut app = App::mock_in(dir, Value::Null, &[]);
    app.see("for shortcuts");
    app.keys("!cat ./no");
    app.see("./notes/");
    app.keys("\t");
    app.see("./notes/todo list.txt");
    app.keys("\t");
    app.until("the quoted path", |s| {
        cursor_row(s) == "! cat './notes/todo list.txt'"
    });
    app.keys("\r");
    app.see("milk");
    app.keys("!ca\t");
    app.until("the earlier command", |s| {
        cursor_row(s) == "! cat './notes/todo list.txt'"
    });
}

#[test]
fn ctrl_r_finds_an_earlier_prompt_and_esc_keeps_the_draft() {
    let mut app = App::mock(Value::Null);
    for text in ["alpha one", "beta two", "alpha three"] {
        app.send(text);
        app.see(&format!("You said: {text}"));
    }
    app.keys("draft");
    app.keys("\x12");
    app.see("Search");
    app.keys("alp");
    app.until("the newest match", |s| cursor_row(s) == "❯ alpha three");
    app.keys("\x12");
    app.until("the older match", |s| cursor_row(s) == "❯ alpha one");
    app.keys(ESC);
    app.until("the draft", |s| cursor_row(s) == "❯ draft");
    app.keys("\x12beta\r");
    app.until("the match in place", |s| cursor_row(s) == "❯ beta two");
    app.gone("esc cancels");
}

#[test]
fn vim_keys_edit_the_draft_and_stay_on_after_a_restart() {
    let mut app = App::mock(Value::Null);
    app.see("Mock Fast");
    app.send("/vim");
    app.see("-- INSERT --");
    app.keys("one two three");
    app.keys(ESC);
    app.see("-- NORMAL --");
    app.keys("0dw");
    app.until("the first word gone", |s| cursor_row(s) == "❯ two three");
    app.keys("A four\r");
    app.see("You said: two three four");
    app.keys(CTRL_C);
    app.keys(CTRL_C);
    assert!(app.ended());
    let dir = app.take_dir();
    let file = dir.path().join("config/tui/ui.json");
    let mode = std::fs::metadata(&file).expect("ui").permissions().mode();
    assert_eq!(mode & 0o777, 0o600);

    let app = App::mock_in(dir, Value::Null, &[]);
    app.see("-- INSERT --");
}

#[test]
fn sibling_configs_do_not_mix_tui_history_or_palette() {
    let dir = tempfile::tempdir().expect("dir");
    let config = dir.path().join("config");
    let first = config.join("work.toml").display().to_string();
    let second = config.join("home.toml").display().to_string();

    // Old releases kept a shared history and UI state here. Leave it for
    // config.toml and never guess which custom profile wrote it.
    let original = [
        (
            config.join("tui/history.jsonl"),
            r#"{"text":"old","cwd":"/"}"#,
        ),
        (config.join("tui/ui.json"), r#"{"vim":true}"#),
        (
            dir.path().join("state/sub2agent/tui.json"),
            r#"{"theme":"none"}"#,
        ),
    ];
    for (file, content) in &original {
        std::fs::create_dir_all(file.parent().expect("parent")).expect("create");
        std::fs::write(file, content).expect("seed");
    }

    let mut app = App::mock_in(dir, Value::Null, &[("SUB2AGENT_CONFIG", first.clone())]);
    app.see("Mock Fast");
    app.gone("-- INSERT --");
    app.send("/theme");
    app.see("Dark ✔");
    app.keys("\x1b[B\r");
    app.see("Theme: Light");
    app.send("/vim");
    app.see("-- INSERT --");
    app.send("first profile message");
    app.see("You said: first profile message");
    app.keys(CTRL_C);
    app.keys(CTRL_C);
    assert!(app.ended());

    let mut app = App::mock_in(app.take_dir(), Value::Null, &[("SUB2AGENT_CONFIG", second)]);
    app.see("Mock Fast");
    app.gone("-- INSERT --");
    app.send("/theme");
    app.see("Dark ✔");
    app.keys(ESC);
    app.send("second profile message");
    app.see("You said: second profile message");
    app.keys(CTRL_C);
    app.keys(CTRL_C);
    assert!(app.ended());

    let mut app = App::mock_in(app.take_dir(), Value::Null, &[("SUB2AGENT_CONFIG", first)]);
    app.see("-- INSERT --");
    app.see("Mock Fast");
    app.keys(UP);
    app.until("first profile history", |s| {
        cursor_row(s) == "❯ first profile message"
    });
    app.keys(CTRL_U);
    app.send("/theme");
    app.see("Light ✔");
    for (file, content) in original {
        assert_eq!(std::fs::read_to_string(file).expect("untouched"), content);
    }
}
