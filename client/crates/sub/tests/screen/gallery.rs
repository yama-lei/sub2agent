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

/// Every row of a frame ends in the last column, whatever is in it.
fn assert_frames_are_closed(name: &str, app: &App, width: u16) {
    app.with(|screen| {
        let mut frames = 0;
        for row in 0..ROWS {
            let at = |column| screen.cell(row, column).map_or("", |cell| cell.contents());
            let ends = match at(0) {
                "┌" => "┐",
                "│" => "│",
                "└" => "┘",
                _ => continue,
            };
            frames += 1;
            let text = screen.contents_between(row, 0, row, width);
            assert_eq!(at(width - 1), ends, "{name} at {width}: {text}");
        }
        assert!(
            frames == 0 || width >= 40,
            "{name} at {width}: {frames} rows"
        );
    });
}

fn check(name: &str, last: &str) {
    for width in WIDTHS {
        let app = play(name, last, width, "cards");
        assert_frames_are_closed(name, &app, width);
    }
    play(name, last, 100, "compact");
}

#[test]
fn every_tool() {
    check("gallery-tools", "That was every tool.");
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
        app.keys("\x1b[B\x1b[B");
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
