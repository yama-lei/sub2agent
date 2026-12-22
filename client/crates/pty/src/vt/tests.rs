//! Ported from internal/testsupport/peer/vt_test.go, with the names kept.

use super::{Glyph, Model};

impl Model {
    /// The text of a row, with `?` for each unknown cell.
    pub(crate) fn row_text(&self, row: usize) -> String {
        let cells = self.grid[row].iter();
        cells
            .map(|c| if c.known { c.glyph.as_str() } else { "?" })
            .collect()
    }
}

fn model(cols: usize, rows: usize, output: &str) -> Model {
    let mut model = Model::new(cols, rows);
    model.feed(output.as_bytes());
    model
}

/// The exact bytes Claude Code sent for the first typed key (2026-12-09):
/// absolute moves, the caret is the real cursor.
#[test]
fn vt_follows_claude_keystroke_frame() {
    assert!(!Model::new(100, 30).certain);
    let mut s = model(100, 30, "\x1b[2J\x1b[28;3H\x1b[?25h");
    assert!(s.certain);
    assert_eq!((s.cy, s.cx), (27, 2));
    s.feed(b"\x1b(B\x0f\x1b[?2004h\x1b[?1000h\x1b[?1006h\x1b[?25l\x1b[H\r\x1b[2C\x1b[27Ba\x1b[K\x1b[30;1H\x1b[28;4H\x1b[?25h");
    let cell = s.cell(27, 2);
    assert_eq!((cell.glyph.as_str(), cell.known), ("a", true));
    assert_eq!((s.cy, s.cx), (27, 3));
    assert!(s.drawable());
    s.feed("\x1b[?25l\x1b[H\r\x1b[3C\x1b[27B中\x1b[30;1H\x1b[28;6H\x1b[?25h".as_bytes());
    let cell = s.cell(27, 3);
    assert_eq!((cell.glyph.as_str(), cell.width), ("中", 2));
    assert!(s.cell(27, 4).glyph.is_empty());
}

#[test]
fn vt_output_before_absolute_position_is_unknown() {
    let mut s = model(20, 5, "hello\r\n");
    assert!(!s.certain && !s.cell(0, 0).known);
    s.feed(b"\x1b[1;1Hhi");
    assert!(s.certain && s.row_text(0).starts_with("hi"));
}

#[test]
fn vt_unsure_width_makes_cursor_uncertain() {
    let mut s = model(20, 5, "\x1b[2J\x1b[1;1Hok😀");
    assert!(!s.certain, "an emoji kept the cursor certain");
    s.feed(b"\x1b[3;4H");
    assert!(s.certain);
    assert_eq!((s.cy, s.cx), (2, 3));
    assert!(!s.cell(0, 0).known);
}

#[test]
fn vt_erase_insert_delete_and_scroll_region() {
    let mut s = model(10, 4, "\x1b[2J\x1b[1;1Habcdef\x1b[1;3H\x1b[2@");
    assert_eq!(s.row_text(0), "ab  cdef  ");
    s.feed(b"\x1b[1;1H\x1b[3P");
    assert_eq!(s.row_text(0), " cdef     ");
    s.feed(b"\x1b[1;3H\x1b[K");
    assert_eq!(s.row_text(0), " c        ");
    // A line feed at row 3 scrolls only rows 2 and 3.
    s.feed(b"\x1b[4;1Hlast\x1b[2;3r\x1b[2;1Htwo\x1b[3;1Hthree\n");
    assert_eq!(s.row_text(1), "three     ");
    assert_eq!(s.row_text(3), "last      ");
    assert_eq!(s.cy, 2);
}

#[test]
fn vt_alt_screen_keeps_primary() {
    let mut s = model(10, 3, "\x1b[2J\x1b[2;2Hprim\x1b[?1049h");
    assert_eq!(s.row_text(1), " ".repeat(10));
    s.feed(b"\x1b[1;1Halt\x1b[?1049l");
    assert_eq!(s.row_text(1), " prim     ");
    assert_eq!((s.cy, s.cx), (1, 5));
}

#[test]
fn vt_pending_wrap() {
    let mut s = model(5, 3, "\x1b[2J\x1b[1;1Habcde");
    assert!(s.wrap_next);
    assert_eq!(s.cx, 4);
    s.feed(b"f");
    assert_eq!((s.cy, s.cx), (1, 1));
    assert_eq!(s.cell(1, 0).glyph, Glyph::new('f'));
}

#[test]
fn vt_pen_is_canonical() {
    let s = model(
        10,
        2,
        "\x1b[1;38;5;174mx\x1b[39my\x1b[48:2::1:2:3mz\x1b[0m\x1b[1;1H\
         \x1b[1;38;5;174mA\x1b[39mB\x1b[22;7mC",
    );
    let pens = [0, 1, 2].map(|col| s.cell(0, col).pen.sgr());
    assert_eq!(pens, ["\x1b[0;1;38;5;174m", "\x1b[0;1m", "\x1b[0;7m"]);
}

#[test]
fn vt_strings_and_graphics() {
    let mut s = model(
        10,
        2,
        "\x1b[2J\x1b[1;1H\x1b]0;title\x07\x1b]8;;http://x\x1b\\ab",
    );
    assert!(s.certain && s.row_text(0).starts_with("ab"));
    s.feed(b"\x1bPq#0;2;0;0;0~~\x1b\\");
    assert!(!s.certain, "sixel graphics kept the screen trusted");
}

#[test]
fn vt_line_drawing_charset_cells_unknown() {
    let s = model(10, 2, "\x1b[2J\x1b[1;1H\x1b(0qq\x1b(Bok");
    assert!(!s.cell(0, 0).known && s.cell(0, 2).known);
}

#[test]
fn vt_resize_in_alt_screen_leaves_cursor_uncertain() {
    for (save, restore) in [("\x1b[?1049h", "\x1b[?1049l"), ("\x1b7", "\x1b8")] {
        let mut s = model(20, 5, &format!("\x1b[2J\x1b[3;4H{save}\x1b[1;1H"));
        s.resize(30, 6);
        s.feed(restore.as_bytes());
        assert!(!s.certain, "{restore:?}");
    }
}

#[test]
fn vt_resize_keeps_half_read_sequence() {
    let mut s = model(20, 5, "\x1b[2J\x1b[3");
    s.resize(30, 6);
    s.feed(b"1m\x1b[1;1Hx");
    assert_eq!(s.cell(0, 0).pen.sgr(), "\x1b[0;31m");
}

#[test]
fn vt_endless_combining_marks_do_not_grow_a_cell() {
    let s = model(
        20,
        5,
        &format!("\x1b[2J\x1b[1;1He{}", "\u{301}".repeat(1000)),
    );
    assert!(!s.cell(0, 0).known);
}
