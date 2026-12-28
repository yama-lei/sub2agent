//! `/help`, `/diff`, `/status`, `/context`, `/theme`, `/login`, `/logout`,
//! `/add-dir`, and the terminal's title and bell.

use std::os::unix::fs::PermissionsExt;
use std::process::Command;
use std::time::{Duration, Instant};

use serde_json::{Value, json};

use crate::harness::{App, Setup};
use crate::{DOWN, ESC};

fn git(dir: &std::path::Path, args: &[&str]) {
    let status = Command::new("git")
        .args(args)
        .current_dir(dir)
        .env("HOME", dir)
        .env("GIT_CONFIG_NOSYSTEM", "1")
        .env("GIT_AUTHOR_NAME", "t")
        .env("GIT_AUTHOR_EMAIL", "t@example.invalid")
        .env("GIT_COMMITTER_NAME", "t")
        .env("GIT_COMMITTER_EMAIL", "t@example.invalid")
        .status()
        .expect("git");
    assert!(status.success(), "git {args:?}");
}

/// Waits for what the terminal was told besides the screen.
fn until_seen(app: &App, what: &str, fits: impl Fn(&crate::harness::Seen) -> bool) {
    let start = Instant::now();
    while !app.seen(&fits) {
        assert!(
            start.elapsed() < Duration::from_secs(10),
            "never saw {what}"
        );
        std::thread::sleep(Duration::from_millis(50));
    }
}

#[test]
fn help_lists_commands_and_keys() {
    // The demo has a /help of its own, which goes first.
    let scenario = json!({"commands": [{"name": "web", "description": "Search"}]});
    let mut app = App::sized(scenario, 100, 60);
    app.see("Mock Fast");
    // The agent tells its commands after the session has opened.
    app.keys("/web");
    app.see("Search");
    app.keys(&"\x7f".repeat(4));
    app.send("/help");
    app.see("Commands");
    app.see("/add-dir <path>");
    app.see("/web");
    app.see("Keys");
    app.see("ctrl+o");
    app.keys(ESC);
    app.see("for shortcuts");
}

#[test]
fn diff_shows_changed_and_new_files() {
    let dir = tempfile::tempdir().expect("dir");
    let root = dir.path();
    git(root, &["init", "-q"]);
    std::fs::write(root.join("a.txt"), "one\n").expect("write");
    git(root, &["add", "a.txt"]);
    git(root, &["commit", "-qm", "first"]);
    std::fs::write(root.join("a.txt"), "one\nsecond line\n").expect("write");
    std::fs::create_dir(root.join("new")).expect("dir");
    std::fs::write(root.join("new/b.txt"), "fresh\n").expect("write");
    let mut app = Setup::new(Value::Null).start_in(dir);
    app.send("/diff");
    app.see("a.txt");
    app.see("new/b.txt");
    app.see("+1 -0");
    app.keys("\r");
    app.see("second line");
    app.keys(ESC);
    app.see("for shortcuts");
}

#[test]
fn diff_outside_a_repository_says_so() {
    let mut app = App::mock(Value::Null);
    app.send("/diff");
    app.see("not in a git repository");
}

#[test]
fn status_and_context_show_the_usage() {
    let scenario = json!({"turns": [{"match": "", "steps": [
        {"usage": {"used": 50_000, "size": 200_000}},
        {"text": "Counted."}
    ]}]});
    let mut app = App::sized(scenario, 100, 40);
    app.send("hello");
    app.see("Counted.");
    app.send("/status");
    app.see("Folder");
    app.see("25% · 50.0k of 200.0k tokens");
    app.keys(ESC);
    app.send("/context");
    app.see("█");
    app.see("25% · 50.0k of 200.0k tokens");
}

#[test]
fn usage_and_cost_open_the_account_page() {
    let mut app = App::mock(Value::Null);
    for name in ["/usage", "/cost"] {
        app.send(name);
        app.see("no API key is set");
        app.keys(ESC);
        app.see("for shortcuts");
    }
}

#[test]
fn login_and_logout_are_hidden_unless_declared() {
    let scenario = json!({"capabilities": {"logout": false}});
    let mut app = App::mock(scenario);
    app.see("Mock Fast");
    app.keys("/log");
    app.see("/log");
    app.gone("/logout");
    app.gone("/login");

    let scenario = json!({"auth_methods": [{"id": "agent", "name": "Agent"}]});
    let mut app = App::mock(scenario);
    app.see("Mock Fast");
    app.keys("/log");
    app.see("/logout");
    app.see("/login");
    app.keys("out\r");
    app.see("Logged out. /login logs in again");
    app.send("/login");
    app.see("Agent");
}

#[test]
fn add_dir_lets_the_agent_work_in_another_folder() {
    let other = tempfile::tempdir().expect("dir");
    let real = other.path().canonicalize().expect("dir");
    let mut app = App::sized(Value::Null, 160, 30);
    app.see("Mock Fast");
    app.send("/add-dir nowhere");
    app.see("No such file");
    app.send(&format!("/add-dir {}", real.display()));
    app.see("Added");
    app.send("which folders?");
    app.see(&format!("Extra folders: {}", real.display()));
}

#[test]
fn add_dir_is_hidden_unless_declared() {
    let scenario = json!({"capabilities": {"additional_directories": false}});
    let mut app = App::mock(scenario);
    app.see("Mock Fast");
    app.keys("/add");
    app.see("/add");
    app.gone("/add-dir");
}

#[test]
fn the_theme_is_kept_and_no_color_wins() {
    let mut app = App::mock(Value::Null);
    app.send("/theme");
    app.see("No colour");
    app.keys(DOWN);
    app.keys("\r");
    app.see("Theme: Light");
    let file = app.dir.path().join("state/sub2agent/tui.json");
    let text = std::fs::read_to_string(&file).expect("tui.json");
    assert!(text.contains("\"light\""), "{text}");
    let mode = std::fs::metadata(&file).expect("meta").permissions().mode();
    assert_eq!(mode & 0o777, 0o600);

    let mut setup = Setup::new(Value::Null);
    setup.env = vec![("NO_COLOR".to_string(), "1".to_string())];
    let mut app = setup.start();
    app.send("/theme");
    app.see("NO_COLOR is set");
    let coloured = app.with(|screen| {
        let (rows, columns) = screen.size();
        (0..rows.get()).any(|row| {
            (0..columns.get()).any(|column| {
                screen.cell(row, column).is_some_and(|cell| {
                    cell.fgcolor() != vt100::Color::Default
                        || cell.bgcolor() != vt100::Color::Default
                })
            })
        })
    });
    assert!(!coloured, "{}", app.text());
}

#[test]
fn the_title_names_the_agent_and_the_bell_rings_when_away() {
    let scenario = json!({"turns": [{"match": "", "steps": [
        {"sleep_ms": 300},
        {"text": "Done."}
    ]}]});
    let mut app = App::mock(scenario);
    until_seen(&app, "a title", |seen| seen.title.starts_with("✻ "));
    app.send("first");
    app.see("Done.");
    std::thread::sleep(Duration::from_millis(300));
    assert_eq!(app.seen(|seen| seen.bells), 0, "looked at: no bell");
    app.keys("\x1b[O");
    app.send("second");
    until_seen(&app, "a bell", |seen| seen.bells == 1);
}

#[test]
fn explicit_theme_in_config_can_be_changed_with_the_picker() {
    let dir = tempfile::tempdir().expect("dir");
    let config = dir.path().join("config/config.toml");
    std::fs::create_dir_all(dir.path().join("config")).expect("dir");
    std::fs::write(&config, "[tui]\ntheme=\"dark\"\nnotify=false\n").expect("prefs");
    let mut app = Setup::new(Value::Null).start_in(dir);
    app.see("Mock Fast");
    app.send("/theme");
    app.see("No colour");
    app.keys(DOWN);
    app.keys("\r");
    app.see("Theme: Light");
    let after = sub_wire::config::read_client_file(&config).expect("prefs");
    assert_eq!(after.tui.theme, Some(sub_wire::config::TuiTheme::Light));
    assert_eq!(after.tui.notify, Some(false));
}

#[test]
fn a_message_taken_back_returns_to_the_input() {
    let scenario = json!({"turns": [{
        "match": "/undo",
        "steps": [{"text": "Took it back."}],
        "meta": {"com.subagent/draft": "fix the pasrer"},
    }]});
    let mut app = App::mock(scenario);
    app.send("/undo");
    app.see("Took it back.");
    app.see("fix the pasrer");
    app.keys("!");
    app.see("fix the pasrer!");
}
