//! Text to styled terminal lines: Markdown, diffs, highlighting, wrapping.
//!
//! Pure functions of their input: no ACP types, no terminal, no I/O. All
//! input is untrusted, so every public function strips control characters
//! and escape sequences itself; callers never have to.
//!
//! Each kind of text has two functions. `markdown_rows`, `plain_rows`,
//! `ansi_rows` and `diff_rows` take a [`Theme`] and return [`Row`]s, which
//! know where a line was wrapped, so [`copy_text`] and [`copy_range`] can
//! give back the text without the wrap breaks. `markdown`, `plain`, `ansi`
//! and `diff` return just the lines in the default theme.
//!
//! The background of a changed diff line is the style of its `Line`. A
//! `Line` drawn as a widget fills its whole row with it; a `Paragraph`
//! colours only the text.

mod ansi;
mod diff;
mod escape;
mod highlight;
mod markdown;
mod row;
mod stream;
mod text;
mod theme;

use ratatui::text::Line;

pub use ansi::ansi_rows;
pub use diff::{change_count, diff_rows, diff_rows_from};
pub use escape::{count_hidden, sanitize};
pub use highlight::preload as preload_highlighting;
pub use row::{Join, Row, copy_range, copy_text, into_lines};
pub use stream::MarkdownStream;
pub use text::plain_rows;
pub use theme::Theme;

/// Renders a complete Markdown document, wrapped to `width` columns.
pub fn markdown(source: &str, width: u16) -> Vec<Line<'static>> {
    into_lines(markdown_rows(source, width, &Theme::default()))
}

/// Renders a complete Markdown document, wrapped to `width` columns.
pub fn markdown_rows(source: &str, width: u16, theme: &Theme) -> Vec<Row> {
    // The stream is the only implementation, so that a document looks the
    // same whether it arrived at once or in pieces.
    let mut stream = MarkdownStream::with_theme(theme.clone());
    stream.push(source);
    stream.into_rows(width)
}

/// Renders plain text, wrapped to `width` columns.
pub fn plain(text: &str, width: u16) -> Vec<Line<'static>> {
    into_lines(plain_rows(text, width, &Theme::default()))
}

/// Renders command output, keeping SGR colours and dropping everything else.
pub fn ansi(output: &str, width: u16) -> Vec<Line<'static>> {
    into_lines(ansi_rows(output, width, &Theme::default()))
}

/// Renders a file change with line numbers; `old` is `None` for a new file.
/// `path` only selects the highlighting; it is not shown.
pub fn diff(path: &str, old: Option<&str>, new: &str, width: u16) -> Vec<Line<'static>> {
    into_lines(diff_rows(path, old, new, width, &Theme::default()))
}

/// Like [`diff`] for a part of a file that starts at line `first`, if known.
pub fn diff_from(
    path: &str,
    old: Option<&str>,
    new: &str,
    first: Option<u32>,
    width: u16,
) -> Vec<Line<'static>> {
    into_lines(diff_rows_from(
        path,
        old,
        new,
        first,
        width,
        &Theme::default(),
    ))
}
