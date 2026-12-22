//! Ported from internal/testsupport/peer/predict_test.go, with the names kept.

use super::*;

/// A predictor and a second model that replays everything it writes: what the
/// user's terminal really shows.
struct Harness {
    p: Predictor,
    terminal: Model,
    now: Instant,
}

impl Harness {
    fn new(always: bool) -> Self {
        let mut h = Self {
            p: Predictor::new(always, 20, 5),
            terminal: Model::new(20, 5),
            now: Instant::now(),
        };
        h.server("\x1b[2J\x1b[3;3H");
        h
    }

    /// One where predictions are shown already.
    fn confirmed() -> Self {
        let mut h = Self::new(true);
        h.p.epoch.confirmed = true;
        h
    }

    fn server(&mut self, output: &str) {
        self.terminal
            .feed(&self.p.server(output.as_bytes(), self.now));
    }

    fn key(&mut self, typed: &str) {
        self.key_bytes(typed.as_bytes());
    }

    fn key_bytes(&mut self, typed: &[u8]) {
        self.terminal.feed(&self.p.key(typed, self.now));
    }

    /// The terminal shows exactly the server's screen.
    #[track_caller]
    fn assert_screens_equal(&self) {
        let (t, s) = (&self.terminal, &self.p.model);
        for row in 0..5 {
            assert_eq!(t.row_text(row), s.row_text(row), "row {row}");
        }
        assert_eq!((t.cy, t.cx), (s.cy, s.cx));
        assert_eq!(t.pen, s.pen);
    }
}

/// What a line editor sends for a glyph at `col` of the third row.
fn echo(glyph: &str, col: usize, cursor: usize) -> String {
    format!(
        "\x1b[?25l\x1b[3;{}H{glyph}\x1b[?25h\x1b[3;{}H",
        col + 1,
        cursor + 1
    )
}

#[test]
fn predict_first_epoch_is_tentative() {
    let mut h = Harness::new(true);
    h.key("a");
    assert_eq!(h.terminal.row_text(2), " ".repeat(20));
    h.now += Duration::from_millis(200);
    h.server(&echo("a", 2, 3));
    assert!(h.p.epoch.confirmed && h.p.pending.is_empty());
    h.key("bc");
    assert!(h.terminal.row_text(2).starts_with("  abc "));
    assert_eq!(h.terminal.cx, 5);
    h.server(&echo("b", 3, 4));
    h.server(&echo("c", 4, 5));
    h.assert_screens_equal();
}

#[test]
fn predict_misprediction_repaints_server_screen() {
    let mut h = Harness::new(true);
    h.key("a");
    h.server(&echo("A", 2, 3)); // a program that writes capitals
    assert!(!h.p.epoch.confirmed);
    assert_eq!(h.p.epoch.misses, 1);
    h.assert_screens_equal();
    h.p.epoch.confirmed = true;
    h.key("xy");
    assert_eq!(&h.terminal.row_text(2)[3..5], "xy");
    h.server(&format!("\x1b[1m{}", echo("X", 3, 4)));
    h.assert_screens_equal();
    h.server(&echo("Y", 4, 5));
    h.assert_screens_equal();
}

#[test]
fn predict_disabled_after_repeated_misses() {
    let mut h = Harness::new(true);
    for col in 2..5 {
        h.key("a");
        h.server(&echo("A", col, col + 1));
    }
    assert!(h.p.epoch.disabled);
    h.key("b");
    assert!(h.p.pending.is_empty());
    h.key("\r");
    assert!(!h.p.epoch.disabled, "a new epoch tries again");
}

#[test]
fn predict_never_predicts_control_keys_enter_or_paste() {
    let paste = "x".repeat(MAX_CHUNK + 1);
    for typed in [
        b"\r".as_slice(),
        b"\x03",
        b"\x1b[A",
        b"\x1b",
        b"\t",
        b"\x1b[200~abc\x1b[201~",
        paste.as_bytes(),
        b"\xff",
    ] {
        let mut h = Harness::confirmed();
        h.key_bytes(typed);
        assert!(h.p.pending.is_empty() && h.p.shown.is_empty(), "{typed:?}");
        h.assert_screens_equal();
    }
}

#[test]
fn predict_timeout_retracts() {
    let mut h = Harness::confirmed();
    h.key("q");
    assert_eq!(h.p.shown.len(), 1);
    h.now = h.p.deadline().unwrap() + Duration::from_millis(1);
    h.terminal.feed(&h.p.tick(h.now));
    assert!(h.p.pending.is_empty());
    h.assert_screens_equal();
}

#[test]
fn predict_backspace() {
    let mut h = Harness::confirmed();
    h.server(&echo("hi", 2, 4));
    h.key("x\x7f");
    assert!(h.p.pending.is_empty());
    assert!(h.terminal.row_text(2).starts_with("  hi "));
    assert_eq!(h.terminal.cx, 4);
    h.key("\x7f"); // erases the server's "i"
    assert!(h.terminal.row_text(2).starts_with("  h  "));
    assert_eq!(h.terminal.cx, 3);
    h.server("\x1b[3;4H\x1b[K");
    assert!(h.p.pending.is_empty() && h.p.epoch.confirmed);
    h.assert_screens_equal();
}

#[test]
fn predict_wide_glyph() {
    let mut h = Harness::confirmed();
    h.key("中");
    assert_eq!(h.terminal.cell(2, 2).glyph, Glyph::new('中'));
    assert_eq!(h.terminal.cx, 4);
    h.server(&echo("中", 2, 4));
    assert!(h.p.pending.is_empty());
    h.assert_screens_equal();
    h.key("😀"); // its width is unsure
    assert!(h.p.pending.is_empty());
}

#[test]
fn predict_adaptive_hides_on_fast_link() {
    let mut h = Harness::new(false);
    h.key("a");
    h.now += Duration::from_millis(5);
    h.server(&echo("a", 2, 3));
    h.key("b");
    assert!(h.p.shown.is_empty(), "shown on a 5 ms link");
    h.now += Duration::from_millis(800);
    h.server(&echo("b", 3, 4));
    h.key("c");
    assert!(matches!(
        h.p.shown[..],
        [Shown {
            underline: true,
            ..
        }]
    ));
}

#[test]
fn predict_not_over_text_or_hidden_cursor() {
    let mut h = Harness::confirmed();
    h.server("\x1b[3;10Hzz\x1b[3;10H");
    h.key("a");
    assert!(h.p.pending.is_empty(), "predicted over text");
    let mut h = Harness::confirmed();
    h.server("\x1b[4;1H\x1b[?25l");
    h.key("a");
    assert!(h.p.pending.is_empty(), "predicted with a hidden cursor");
}

#[test]
fn predict_pen_survives_retract() {
    let mut h = Harness::confirmed();
    h.server("\x1b[1;31m");
    h.key("ab");
    h.server("\x1b[3;3HAB\x1b[3;5H");
    h.assert_screens_equal();
}
