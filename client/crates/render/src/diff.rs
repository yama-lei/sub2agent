//! A file change with line numbers.

use std::borrow::Cow;
use std::ops::Range;
use std::time::Duration;

use ratatui::style::Style;
use similar::{Algorithm, DiffOp, TextDiff, capture_diff_slices};
use unicode_segmentation::UnicodeSegmentation;

use crate::Theme;
use crate::escape::sanitize;
use crate::highlight::Highlighter;
use crate::row::Row;
use crate::text::{Prefix, Text, layout};

/// Unchanged lines shown around a change.
const CONTEXT: usize = 3;
/// Past this the diff gets coarser instead of slower.
const TIME_LIMIT: Duration = Duration::from_millis(200);
/// Lines with more words than this get no word-level marks.
const MAX_WORDS: usize = 400;

/// Renders a file change with line numbers; `old` is `None` for a new file.
/// `path` only selects the highlighting; it is not shown.
pub fn diff_rows(path: &str, old: Option<&str>, new: &str, width: u16, theme: &Theme) -> Vec<Row> {
    diff_rows_from(path, old, new, Some(1), width, theme)
}

/// Like [`diff_rows`] for a part of a file that starts at line `first`;
/// without line numbers if nobody knows where that is.
pub fn diff_rows_from(
    path: &str,
    old: Option<&str>,
    new: &str,
    first: Option<u32>,
    width: u16,
    theme: &Theme,
) -> Vec<Row> {
    let (old, new) = normal(old.unwrap_or(""), new);
    let old: Vec<&str> = old.split_inclusive('\n').collect();
    let new: Vec<&str> = new.split_inclusive('\n').collect();
    let diff = compare(&old, &new);
    let before = first.map(|first| usize::try_from(first.saturating_sub(1)).unwrap_or(0));
    let digits = before.map_or(0, |before| {
        (before + old.len().max(new.len())).to_string().len()
    });
    let mut view = View {
        theme,
        width,
        digits,
        before,
        rows: Vec::new(),
    };
    for (index, hunk) in diff.grouped_ops(CONTEXT).iter().enumerate() {
        if index > 0 {
            let mut prefix = Prefix::default();
            prefix.push(&format!("{:>digits$}", "⋮"), theme.muted, true);
            view.row(&Text::default(), prefix, Style::new());
        }
        // Both sides are highlighted on their own, starting at the hunk.
        let mut old_code = Highlighter::for_path(path, theme);
        let mut new_code = old_code.clone();
        for op in hunk {
            let (old_range, new_range) = (op.old_range(), op.new_range());
            if matches!(op, DiffOp::Equal { .. }) {
                for new_index in new_range {
                    let line = clean(new[new_index]);
                    old_code.line(&line, theme, &mut Text::default());
                    let mut text = Text::default();
                    new_code.line(&line, theme, &mut text);
                    view.line(new_index, ' ', &text);
                }
                continue;
            }
            let old_lines: Vec<String> = old[old_range.clone()].iter().map(|l| clean(l)).collect();
            let new_lines: Vec<String> = new[new_range.clone()].iter().map(|l| clean(l)).collect();
            // Only lines that replace each other one to one are comparable.
            let words: Vec<_> = if old_lines.len() == new_lines.len() {
                let pairs = old_lines.iter().zip(&new_lines);
                pairs.map(|(a, b)| changed_words(a, b)).collect()
            } else {
                Vec::new()
            };
            for (offset, line) in old_lines.iter().enumerate() {
                let mut text = changed_line(line, &mut old_code, theme);
                if let Some((removed, _)) = words.get(offset) {
                    text.patch(removed, theme.removed_word);
                }
                view.line(old_range.start + offset, '-', &text);
            }
            for (offset, line) in new_lines.iter().enumerate() {
                let mut text = changed_line(line, &mut new_code, theme);
                if let Some((_, added)) = words.get(offset) {
                    text.patch(added, theme.added_word);
                }
                if old_lines.len() == new_lines.len() && old_lines[offset] == *line {
                    let note = "  (line end or invisible characters changed)";
                    text.push(note, theme.on_change(theme.muted));
                }
                view.line(new_range.start + offset, '+', &text);
            }
        }
    }
    view.rows
}

/// How many lines a change adds and removes.
pub fn change_count(old: Option<&str>, new: &str) -> (usize, usize) {
    let (old, new) = normal(old.unwrap_or(""), new);
    let old: Vec<&str> = old.split_inclusive('\n').collect();
    let new: Vec<&str> = new.split_inclusive('\n').collect();
    let diff = compare(&old, &new);
    let changed = diff
        .ops()
        .iter()
        .filter(|op| !matches!(op, DiffOp::Equal { .. }));
    changed.fold((0, 0), |(added, removed), op| {
        (added + op.new_range().len(), removed + op.old_range().len())
    })
}

/// Agents send fragments without a last line end. It says nothing about
/// that line, unless it is all that changed.
fn normal<'a>(old: &'a str, new: &'a str) -> (Cow<'a, str>, Cow<'a, str>) {
    let full = |text: &'a str| match text {
        "" => Cow::Borrowed(text),
        text if text.ends_with('\n') => Cow::Borrowed(text),
        text => Cow::Owned(format!("{text}\n")),
    };
    let (full_old, full_new) = (full(old), full(new));
    if full_old == full_new {
        (Cow::Borrowed(old), Cow::Borrowed(new))
    } else {
        (full_old, full_new)
    }
}

/// The raw lines are compared, so a change that only touches line ends or
/// invisible characters still shows up.
fn compare<'a>(old: &'a [&'a str], new: &'a [&'a str]) -> TextDiff<'a, 'a, 'a, str> {
    TextDiff::configure()
        .algorithm(Algorithm::Myers)
        .timeout(TIME_LIMIT)
        .diff_slices(old, new)
}

/// A line as it can be shown.
fn clean(line: &str) -> String {
    let line = line.strip_suffix('\n').unwrap_or(line);
    let line = line.strip_suffix('\r').unwrap_or(line);
    sanitize(line).replace('\n', " ")
}

fn changed_line(line: &str, highlighter: &mut Highlighter, theme: &Theme) -> Text {
    let mut text = Text::default();
    highlighter.line(line, theme, &mut text);
    text.map_styles(|style| theme.on_change(style));
    text
}

struct View<'a> {
    theme: &'a Theme,
    width: u16,
    digits: usize,
    /// Lines of the file before the shown part, if known.
    before: Option<usize>,
    rows: Vec<Row>,
}

impl View<'_> {
    /// `index` counts from 0, the shown number from 1.
    fn line(&mut self, index: usize, sign: char, text: &Text) {
        let (sign_style, line_style) = match sign {
            '+' => (self.theme.added_sign, self.theme.added),
            '-' => (self.theme.removed_sign, self.theme.removed),
            _ => (Style::new(), Style::new()),
        };
        let number_style = if sign == ' ' {
            self.theme.muted
        } else {
            sign_style
        };
        let mut prefix = Prefix::default();
        if let Some(before) = self.before {
            let number = format!("{:>1$} ", before + index + 1, self.digits);
            prefix.push(&number, number_style, true);
        }
        prefix.push(&format!("{sign} "), sign_style, true);
        self.row(text, prefix, line_style);
    }

    fn row(&mut self, text: &Text, first: Prefix, style: Style) {
        let mut rest = Prefix::default();
        rest.push(&" ".repeat(first.width()), Style::new(), true);
        layout(text, first, rest, self.width, style, &mut self.rows);
    }
}

type Ranges = Vec<Range<usize>>;

/// The parts of two lines that differ, or nothing if most of them does.
fn changed_words(old: &str, new: &str) -> (Ranges, Ranges) {
    let (a, b) = (words(old), words(new));
    if a.len() > MAX_WORDS || b.len() > MAX_WORDS {
        return Default::default();
    }
    let ops = capture_diff_slices(Algorithm::Myers, &a, &b);
    let same: usize = ops
        .iter()
        .filter(|op| matches!(op, DiffOp::Equal { .. }))
        .flat_map(|op| &a[op.old_range()])
        .map(|word| word.trim().len())
        .sum();
    if same * 2 < old.trim().len().min(new.trim().len()) {
        return Default::default();
    }
    let ranges = |words: &[&str], range: fn(&DiffOp) -> Range<usize>| {
        let start = |index: usize| words[..index].iter().map(|w| w.len()).sum::<usize>();
        ops.iter()
            .filter(|op| !matches!(op, DiffOp::Equal { .. }))
            .map(|op| start(range(op).start)..start(range(op).end))
            .filter(|range| !range.is_empty())
            .collect()
    };
    (ranges(&a, DiffOp::old_range), ranges(&b, DiffOp::new_range))
}

/// Splits into identifiers and single characters.
fn words(line: &str) -> Vec<&str> {
    let mut out = Vec::new();
    let mut start = 0;
    let mut in_word = false;
    for (at, g) in line.grapheme_indices(true) {
        let word = g.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_');
        if at > start && !(word && in_word) {
            out.push(&line[start..at]);
            start = at;
        }
        in_word = word;
    }
    if start < line.len() {
        out.push(&line[start..]);
    }
    out
}
