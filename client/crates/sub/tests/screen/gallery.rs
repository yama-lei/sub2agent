//! Plays the gallery fixtures of the mock agent on terminals of several
//! widths. `SUB_SCREENS=<folder>` also writes the screens there, to look at.

use std::path::Path;

use serde_json::Value;

use crate::harness::{App, Setup};

/// More rows than any gallery needs, so that all of it is on the screen.
const ROWS: u16 = 700;
const WIDTHS: [u16; 3] = [32, 60, 100];

fn fixture(name: &str) -> Value {
    let path = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../mock-agent/fixtures")
        .join(format!("{name}.json"));
    serde_json::from_slice(&std::fs::read(path).expect("fixture")).expect("json")
}

fn start(name: &str, width: u16, rows: u16, layout: &str) -> App {
    let mut setup = Setup::new(fixture(name));
    (setup.columns, setup.rows) = (width, rows);
    setup.env.push(("SUB_MOCK_SPEED".into(), "0".into()));
    let dir = tempfile::tempdir().expect("dir");
    std::fs::create_dir(dir.path().join("config")).expect("config");
    let config = format!("[tui]\nlayout = \"{layout}\"\n");
    std::fs::write(dir.path().join("config/config.toml"), config).expect("config");
    let mut app = setup.start_in(dir);
    app.send("go");
    app
}

/// Writes down the screen for people to look at.
fn save(app: &App, file: &str) {
    if let Some(folder) = std::env::var_os("SUB_SCREENS") {
        let folder = Path::new(&folder);
        std::fs::create_dir_all(folder).expect("folder");
        let screen = app.with(crate::harness::rows);
        std::fs::write(folder.join(format!("{file}.txt")), screen).expect("screen");
        let ansi = app.with(vt100::Screen::contents_formatted);
        std::fs::write(folder.join(format!("{file}.ansi")), ansi).expect("screen");
    }
}

/// The gallery up to `last`.
fn play(name: &str, last: &str, width: u16, layout: &str) -> App {
    let app = start(name, width, ROWS, layout);
    app.see(last);
    save(&app, &format!("{name}-{layout}-{width}"));
    app
}

/// A rail belongs to the call above it, and narrow screens have none.
fn assert_rails_follow_a_call(name: &str, app: &App, width: u16) {
    app.with(|screen| {
        let at = |row| screen.cell(row, 0).map_or("", |cell| cell.contents());
        for row in (1..ROWS).filter(|row| at(*row) == "│") {
            let text = screen.contents_between(row, 0, row, width);
            assert!(width >= 40, "{name} at {width}: {text}");
            assert!(
                matches!(at(row - 1), "│" | "●" | "✓" | "✗" | "!" | "○"),
                "{name} at {width}: {text}"
            );
        }
    });
}

fn check(name: &str, last: &str) {
    for width in WIDTHS {
        let app = play(name, last, width, "cards");
        assert_rails_follow_a_call(name, &app, width);
    }
    play(name, last, 100, "compact");
}

#[test]
fn every_tool() {
    check("gallery-tools", "That was every tool.");
}

#[test]
fn success_is_quiet_and_failure_says_why() {
    let app = play("gallery-tools", "That was every tool.", 100, "cards");
    let text = app.text();
    // Redrawn rows may end in spaces.
    let text: String = text
        .lines()
        .map(|row| format!("{}\n", row.trim_end()))
        .collect();
    for shown in [
        "✓ Edit src/pool.js  +1 · −2\n",
        "✗ $ npm run lint  exit 1\n",
        "'depth' is never used",
        "String to replace not found in file.",
        "! Explored 2 files, 3 searches  1 failed\n",
    ] {
        assert!(text.contains(shown), "{shown}: {text}");
    }
    for hidden in ["export const DEPTH = 4", "pool drains"] {
        assert!(!text.contains(hidden), "{hidden}: {text}");
    }
}

#[test]
fn running_tools() {
    check("gallery-running", "Everything is running.");
}

#[test]
fn hard_output() {
    check("gallery-output", "Those were the hard ones.");
}

#[test]
fn edits() {
    check("gallery-edits", "Those were the edits.");
}

#[test]
fn messages() {
    check("gallery-text", "never closed");
}

#[test]
fn subagents() {
    check("gallery-agents", "Those were the subagents.");
}

#[test]
fn checklists() {
    check("gallery-plans", "The plan is done.");
}

#[test]
fn questions() {
    for width in WIDTHS {
        let mut app = start("gallery-questions", width, 40, "cards");
        let look = |app: &App, step: &str| save(app, &format!("questions-{width}-{step}"));
        app.question("Three metres");
        look(&app, "1-one");
        app.keys("2");
        app.question("Kelp");
        app.keys("13");
        app.see("☒ 海胆");
        app.keys("5");
        app.see("type your answer");
        app.keys("starfish");
        app.see("starfish");
        look(&app, "2-many");
        app.keys("\r\r");
        app.question("SQLite");
        look(&app, "3-several");
        app.keys("2");
        app.see("Windows");
        app.keys("15");
        app.see("Stacked");
        app.keys("\x1b[B");
        app.see("│ │    list     │");
        look(&app, "4-preview");
        app.keys("\r");
        app.see("小潮池");
        app.keys("\x1b[C");
        app.see("Submit these answers");
        look(&app, "5-review");
        app.keys("1");
        app.question("tide station");
        look(&app, "6-form");
        app.keys("8443970\t\t\t\t\t\r");
        app.question("3. Reject");
        look(&app, "7-command");
        app.keys("1");
        app.see("+ depth = 4");
        app.question("3. Reject");
        look(&app, "8-edit");
        app.keys("1");
        app.see("Those were the questions.");
        look(&app, "9-done");
    }
}

/// All that the user had stopped looked like it had gone wrong.
#[test]
fn what_the_user_stopped_does_not_look_failed() {
    let mut app = start("gallery-running", 60, 60, "cards");
    app.see("Everything is running.");
    app.keys(crate::ESC);
    app.see("Interrupted.");
    save(&app, "gallery-stopped-cards-60");
    let text = app.text();
    for shown in [
        "○ $ sleep 600  stopped",
        "○ Edit src/pool.js  +1 · −1 · stopped",
        "○ Explored 1 file, 1 search  1 stopped",
        "○ 2 agents  2 stopped",
    ] {
        assert!(text.contains(shown), "{shown}: {text}");
    }
    assert!(!text.contains("failed") && !text.contains('✗'), "{text}");
}

#[test]
fn agy_questions_and_checklist() {
    for width in WIDTHS {
        let mut setup = Setup::new(fixture("gallery-agy"));
        (setup.columns, setup.rows) = (width, 36);
        let mut app = setup.start();
        let look = |app: &App, step: &str| save(app, &format!("agy-{width}-{step}"));
        app.send("go");
        app.question("1. Go (Recommended)");
        assert!(!app.text().contains("Optional free-form"), "{}", app.text());
        look(&app, "1-one");
        app.keys("2");
        app.question("1. ☐ Linux");
        app.keys("1");
        app.see("☒ Linux");
        // Words go to the answer of one's own without choosing it first.
        app.keys("手机");
        app.see("☒ 手机");
        look(&app, "2-own");
        app.keys("\r\r");
        app.see("Submit these answers");
        look(&app, "3-review");
        app.keys("1");
        app.see("└ ● Look at");
        app.see("> Linux, 手机");
        look(&app, "4-working");
        app.see("● 把潮池的深度");
        app.see("1/4 steps");
        look(&app, "5-next");
        app.see("That was all of agy.");
        app.gone("└ ");
        app.see("2/4 done · 1 skipped");
        look(&app, "6-done");
        for hidden in ["update_steps", "ask_question", "in_progress", "(no answer)"] {
            assert!(!app.text().contains(hidden), "{hidden}: {}", app.text());
        }
    }
}

/// `questions-keys`, whose agent repeats here what it was sent.
fn keys_with_answers() -> Value {
    let text = fixture("questions-keys").to_string();
    let echo = text.replace(
        "Thanks, I will go on with that.",
        "The agent got {{elicitation}}",
    );
    assert_ne!(text, echo);
    serde_json::from_str(&echo).expect("json")
}

#[test]
fn tab_moves_between_questions_and_arrows_between_answers() {
    const TAB: &str = "\t";
    const SHIFT_TAB: &str = "\x1b[Z";
    const UP: &str = "\x1b[A";
    const DOWN: &str = "\x1b[B";
    for width in WIDTHS {
        let mut setup = Setup::new(keys_with_answers());
        (setup.columns, setup.rows) = (width, 36);
        let mut app = setup.start();
        let look = |app: &App, step: &str| save(app, &format!("keys-{width}-{step}"));
        app.send("go");
        // The first answer has the focus from the start.
        app.question("❯ 1. Go (Recommended)");
        look(&app, "1-first");
        for (key, focus) in [
            (DOWN, "❯ 2. Rust"),
            (UP, "❯ 1. Go"),
            (UP, "❯ 4. Type"),
            (DOWN, "❯ 1. Go"),
            (TAB, "❯ 1. ☐ Linux"),
            (TAB, "❯ 1. npm"),
            (SHIFT_TAB, "❯ 1. ☐ Linux"),
            (TAB, "❯ 1. npm"),
            (TAB, "❯ 1. Submit these answers"),
            // Around, in both directions.
            (TAB, "❯ 1. Go"),
            (SHIFT_TAB, "❯ 1. Submit these answers"),
        ] {
            app.keys(key);
            app.see(focus);
        }
        // Looking at an answer does not give it.
        app.see("> (no answer)");
        app.keys(TAB);
        app.see("❯ 1. Go");
        app.keys(DOWN);
        app.see("❯ 2. Rust");
        app.keys("\r");
        app.see("❯ 1. ☐ Linux");
        app.keys(" ");
        app.see("❯ 1. ☒ Linux");
        // Back at the answer that was given.
        app.keys(SHIFT_TAB);
        app.see("❯ 2. ✓ Rust");
        look(&app, "2-back");
        app.keys(TAB);
        app.see("❯ 1. ☒ Linux");
        app.keys(TAB);
        app.see("❯ 1. npm");
        // Also out of the answer in one's own words.
        app.keys("先不发布");
        app.see("先不发布");
        app.keys(TAB);
        app.see("❯ 1. Submit these answers");
        look(&app, "3-review");
        app.keys("\r");
        app.see("The agent got");
        app.gone("esc to interrupt");
        app.gone("Working…");
        look(&app, "4-sent");
        let sent: String = app.text().split_whitespace().collect();
        let all = r#"{"q0":"Rust","q1":["Linux"],"q2_other":"先不发布"}"#;
        assert!(sent.contains(all), "{sent}");
    }
}

#[test]
fn enter_answers_a_single_question_with_the_first_answer() {
    let mut app = Setup::new(keys_with_answers()).start();
    app.send("one");
    app.question("❯ 1. Go (Recommended)");
    // There is no other question to go to.
    app.keys("\x1b[B\t");
    app.see("❯ 2. Rust");
    app.keys("\x1b[A\r");
    app.see(r#"The agent got {"q0":"(Recommended) Go"}"#);
}
