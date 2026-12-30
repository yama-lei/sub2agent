//! Earlier conversations: choosing, reopening, deleting, leaving.

use serde_json::{Value, json};

use crate::harness::{App, Setup, cursor_row};
use crate::{CTRL_C, DOWN, ESC};

const DELETE: &str = "\x1b[3~";

fn said(text: &str) -> Value {
    json!({"sessionUpdate": "user_message_chunk", "content": {"type": "text", "text": text}})
}

fn answered(text: &str) -> Value {
    json!({"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": text}})
}

/// Three conversations, one of them in another folder.
fn stored() -> Value {
    let session = |id: &str, cwd: &str, title: &str, time: &str| {
        json!({"session_id": id, "cwd": cwd, "title": title, "updated_at": time, "history": [
            said(&format!("question of {id}")), answered(&format!("answer of {id}"))]})
    };
    json!({"sessions": [
        session("old", "{dir}", "Fix the parser", "2026-01-01T00:00:00Z"),
        session("new", "{dir}", "Write the manual", "2026-02-01T00:00:00Z"),
        session("far", "/elsewhere", "Another folder", "2026-03-01T00:00:00Z"),
    ]})
}

fn without(capability: &str, mut scenario: Value) -> Value {
    let mut all = json!({"load_session": true, "list": true, "resume": true,
                         "close": true, "delete": true});
    all[capability] = json!(false);
    scenario["capabilities"] = all;
    scenario
}

fn quit(app: &mut App) {
    app.keys(CTRL_C);
    app.see("again to exit");
    app.keys(CTRL_C);
    assert!(app.ended());
    app.assert_restored();
}

#[test]
fn a_conversation_is_found_by_its_title_and_goes_on() {
    let mut app = App::mock(stored());
    app.send("hello");
    app.see("You said: hello");
    app.keys("/resume\r");
    app.see("Resume a conversation");
    app.see("Write the manual");
    app.see("Fix the parser");
    assert!(!app.text().contains("Another folder"), "{}", app.text());
    app.keys("pars");
    app.gone("Write the manual");
    app.keys("\r");
    app.see("❯ question of old");
    app.see("● answer of old");
    app.see("Fix the parser ──");
    app.gone("You said: hello");
    app.send("and now?");
    app.see("You said: and now?");
}

#[test]
fn the_list_is_left_with_escape_and_an_open_one_is_not_deleted() {
    let mut app = App::mock(stored());
    app.send("hello");
    app.see("You said: hello");
    app.gone("Working");
    app.keys("/resume\r");
    app.see("✔");
    app.keys(DELETE);
    app.see("cannot be deleted");
    app.keys(DOWN);
    app.keys(DELETE);
    app.see("Delete this for good?");
    app.keys(ESC);
    app.gone("Delete this for good?");
    app.see("Write the manual");
    app.keys(DELETE);
    app.see("Delete this for good?");
    app.keys(DELETE);
    app.gone("Write the manual");
    app.see("Fix the parser");
    app.keys(ESC);
    app.gone("Resume a conversation");
    app.see("You said: hello");
}

#[test]
fn clear_starts_a_new_conversation_and_stops_the_old_one() {
    let mut app = App::mock(Value::Null);
    app.send("slow");
    app.see("Working…");
    app.keys("/new\r");
    app.gone("❯ slow");
    app.send("fresh");
    app.see("You said: fresh");
    assert!(!app.text().contains("another session"), "{}", app.text());
}

#[test]
fn continue_opens_the_newest_conversation_of_this_folder() {
    let mut app = Setup::new(stored()).args(&["--continue"]).start();
    app.see("● answer of new");
    app.send("more");
    app.see("You said: more");
    quit(&mut app);
    // On the normal screen, for later.
    app.see("Write the manual");
    app.see("sub-next run --resume=new -- ");
}

#[test]
fn continue_without_earlier_conversations_starts_a_new_one() {
    let mut app = Setup::new(Value::Null).args(&["--continue"]).start();
    app.see("Nothing to continue");
    app.keys("hello\r");
    app.see("You said: hello");
}

#[test]
fn resume_takes_an_id_a_title_or_asks() {
    let app = Setup::new(stored()).args(&["--resume", "old"]).start();
    app.see("● answer of old");
    let app = Setup::new(stored())
        .args(&["--resume", "write the manual"])
        .start();
    app.see("● answer of new");
    let mut app = Setup::new(stored()).args(&["--resume"]).start();
    app.see("Write the manual");
    app.keys(DOWN);
    app.keys("\r");
    app.see("● answer of old");
    let mut app = Setup::new(stored()).args(&["--resume", "pars"]).start();
    app.see("search: pars");
    app.see("1 of 2");
    // Leaving the list starts a new conversation.
    app.keys(ESC);
    app.see("2 of 2");
    app.keys(ESC);
    app.send("hello");
    app.see("You said: hello");
}

#[test]
fn an_agent_that_cannot_replay_says_so_and_goes_on() {
    let mut app = Setup::new(without("load_session", stored()))
        .args(&["-r", "old"])
        .start();
    app.see("cannot show its earlier messages");
    app.send("more");
    app.see("You said: more");
}

#[test]
fn a_conversation_that_is_gone_leads_back_to_the_open_one() {
    // Without a list the id is taken as it is.
    let app = Setup::new(without("list", stored()))
        .args(&["--resume", "lost"])
        .start();
    app.see("The conversation could not be opened");

    let mut scenario = without("delete", stored());
    scenario["broken_sessions"] = json!(["new"]);
    let mut app = App::mock(scenario);
    app.send("hello");
    app.see("You said: hello");
    app.gone("Working");
    app.keys("/resume\r");
    app.see("Write the manual");
    assert!(!app.text().contains("del delete"), "{}", app.text());
    app.keys("manual\r");
    app.see("The conversation could not be opened");
    app.see("You said: hello");
    app.send("still here");
    app.see("You said: still here");
}

#[test]
fn what_the_agent_cannot_do_is_not_offered() {
    let mut app = App::mock(without("list", stored()));
    app.see("for shortcuts");
    // The agent may publish /help and /echo after the first frame, moving
    // /clear off the first page. Filter both commands before inspecting it.
    app.see("Mock Fast");
    app.keys("/cle");
    app.see("/clear");
    app.keys("\x7f\x7f\x7fres");
    app.see("❯ /res");
    std::thread::sleep(std::time::Duration::from_millis(300));
    assert!(!app.text().contains("/resume"), "{}", app.text());
}

#[test]
fn a_message_written_while_a_conversation_opens_is_sent_to_it() {
    let mut app = Setup::new(stored()).args(&["-c"]).start();
    app.see("Type a message");
    app.keys("early\r");
    app.see("● answer of new");
    app.see("You said: early");
    app.until("an empty composer", |s| cursor_row(s) == "❯");
}

#[test]
fn a_conversation_without_messages_leaves_no_farewell() {
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    quit(&mut app);
    assert!(!app.text().contains("--resume"), "{}", app.text());
}

#[test]
fn farewell_never_prints_arbitrary_agent_arguments() {
    let dir = tempfile::tempdir().expect("dir");
    let path = dir.path().join("scenario.json");
    let stored = stored().to_string().replace(
        "{dir}",
        &dir.path()
            .canonicalize()
            .expect("dir")
            .display()
            .to_string(),
    );
    std::fs::write(&path, stored).expect("scenario");
    let agent = [
        "sh".into(),
        "-c".into(),
        "exec \"$1\" --scenario \"$2\"".into(),
        "SECRET_FAREWELL_FLAG".into(),
        crate::harness::mock_agent().display().to_string(),
        path.display().to_string(),
    ];
    let mut app = Setup::new(Value::Null).args(&["-c"]).run(dir, &agent);
    app.see("answer of new");
    quit(&mut app);
    app.see("--resume=new");
    assert!(
        !app.text().contains("SECRET_FAREWELL_FLAG"),
        "{}",
        app.text()
    );
}

/// After reopening, the stopped edit was "failed" and nothing said why.
#[test]
fn an_interrupted_turn_still_says_so_after_resuming() {
    let mut app = App::mock(Value::Null);
    app.send("edit it");
    app.question("Do you want to make this change?");
    app.keys(ESC);
    app.see("Interrupted.");
    app.see("○ Edit demo.txt");
    app.keys("/clear\r");
    app.gone("Interrupted.");
    app.send("hello");
    app.see("You said: hello");
    app.gone("Working");
    app.keys("/resume\r");
    app.see("Resume a conversation");
    app.keys("edit");
    app.see("1 of 2");
    app.keys("\r");
    app.see("● You said: edit it");
    app.see("○ Edit demo.txt");
    app.see("Interrupted.");
    let text = app.text();
    assert!(
        !text.contains("failed") && !text.contains("[Request"),
        "{text}"
    );
}
