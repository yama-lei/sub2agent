//! The targets of the plan: usable within 100 ms, keys on the screen within
//! 16 ms with 10,000 blocks. Run with `--release -- --nocapture` for numbers.

use std::time::{Duration, Instant};

use serde_json::{Value, json};

use crate::harness::App;

/// Debug builds and busy test machines get more room.
const SLACK: u32 = if cfg!(debug_assertions) { 10 } else { 1 };

#[track_caller]
fn check(what: &str, mut times: Vec<Duration>, target: Duration) {
    times.sort_unstable();
    let at = |percent: usize| times[(times.len() - 1) * percent / 100];
    println!(
        "{what}: p50 {:.1?}, p95 {:.1?}, max {:.1?}",
        at(50),
        at(95),
        at(100)
    );
    assert!(at(95) <= target * SLACK, "{what}: {:?}", at(95));
}

/// Text as one update; the `text` step of the mock agent streams slowly.
fn chunk(text: &str) -> Value {
    json!({"update": {"sessionUpdate": "agent_message_chunk",
                      "content": {"type": "text", "text": text}}})
}

fn type_keys(app: &mut App, count: usize) -> Vec<Duration> {
    (1..=count)
        .map(|n| {
            // Not in step with the frames.
            std::thread::sleep(Duration::from_millis(11 + n as u64 % 7));
            let start = Instant::now();
            app.keys("x");
            let column = u16::try_from(2 + n).expect("column");
            app.until("the key", |s| s.cursor_position().1 == column);
            start.elapsed()
        })
        .collect()
}

#[test]
fn the_window_opens_at_once() {
    let times = (0..10)
        .map(|_| {
            let app = App::mock(Value::Null);
            app.until("the composer", |s| s.contents().contains("Type a message"));
            app.started.elapsed()
        })
        .collect();
    check("start", times, Duration::from_millis(100));
}

#[test]
fn keys_are_fast_with_ten_thousand_blocks() {
    let mut steps = Vec::new();
    for n in 0..5000 {
        steps.push(chunk(&format!(
            "Message **{n}** with `code` in a [line](http://x).\n\n- a\n- b\n"
        )));
        steps.push(json!({"update": {
            "sessionUpdate": "tool_call", "toolCallId": format!("t{n}"), "title": format!("Run {n}"),
            "kind": "execute", "status": "completed",
            "content": [{"type": "content", "content": {"type": "text", "text": "1\n2\n3\n4\n5\n6"}}]
        }}));
    }
    steps.push(json!({"text": "ALL DONE"}));
    // Longer than the typing takes on a slow machine; nobody waits for its end.
    let stream: Vec<_> = (0..20000)
        .flat_map(|n| [chunk(&format!("word{n} ")), json!({"sleep_ms": 1})])
        .collect();
    let mut app = App::sized(
        json!({"turns": [{"match": "fill", "steps": steps}, {"match": "stream", "steps": stream}]}),
        200,
        50,
    );
    app.send("fill");
    app.see("ALL DONE");
    app.gone("Working");
    let target = Duration::from_millis(16);
    check("key, at the end", type_keys(&mut app, 150), target);
    app.keys("\x15");

    let pages = (0..50)
        .map(|_| {
            let before = app.text();
            let start = Instant::now();
            app.keys("\x1b[5~");
            app.until("another page", |s| s.contents() != before);
            start.elapsed()
        })
        .collect();
    check("page up", pages, target);
    check("key, scrolled up", type_keys(&mut app, 100), target);
    app.keys("\x15\x1b[1;5F");

    app.send("stream");
    app.see("word10 ");
    check(
        "key, while output streams",
        type_keys(&mut app, 150),
        target,
    );
    app.see("Working");
}
