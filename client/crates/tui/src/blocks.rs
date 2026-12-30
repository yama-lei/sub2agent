//! One conversation block as styled lines.

use ratatui::style::Style;
use ratatui::text::{Line, Span};
use sub_core::{BlockKind, NoticeLevel, Shell, ShellState, Step, StepState};

use crate::cards::{self, View};
use crate::theme;

const OUTPUT_PREVIEW: usize = 4;
/// Enough to fill the preview rows on any screen.
const PREVIEW_LINE_CHARS: usize = 2000;

pub fn render(kind: &BlockKind, view: View<'_>) -> Vec<Line<'static>> {
    let View {
        width, expanded, ..
    } = view;
    let inner = width.saturating_sub(2).max(1);
    match kind {
        BlockKind::User(text) => hang(
            sub_render::plain(text, inner)
                .into_iter()
                .map(|line| line.patch_style(theme::BOLD))
                .collect(),
            Span::styled("❯ ", theme::ACCENT),
            "  ",
        ),
        BlockKind::Agent { text, .. } => agent(sub_render::markdown(text, inner)),
        BlockKind::Thought { text, open } => thought(text, *open, inner, expanded),
        BlockKind::Tool(call) => cards::calls(&[call], None, view),
        BlockKind::Asked(asked) => cards::asked(asked, view),
        BlockKind::Shell(shell) => command(shell, width, expanded),
        BlockKind::Plan(steps) => plan(steps, width, expanded),
        BlockKind::Notice { level, text } => {
            let (mark, style) = match level {
                NoticeLevel::Info => ("· ", theme::DIM),
                NoticeLevel::Warning => ("! ", theme::WARN),
                NoticeLevel::Error => ("✗ ", theme::ERROR),
            };
            hang(
                styled(sub_render::plain(text, inner), style),
                Span::styled(mark, style),
                "  ",
            )
        }
    }
}

pub fn agent(mut lines: Vec<Line<'static>>) -> Vec<Line<'static>> {
    // Agents like to start with empty lines; the marker belongs to the text.
    let text = lines.iter().position(|line| line.width() > 0);
    lines.drain(..text.unwrap_or(lines.len()));
    hang(lines, Span::styled("● ", theme::ASK), "  ")
}

/// True when the block has more to show than its folded form.
pub fn foldable(kind: &BlockKind) -> bool {
    matches!(
        kind,
        BlockKind::Tool(_) | BlockKind::Shell(_) | BlockKind::Thought { .. } | BlockKind::Plan(_)
    )
}

fn thought(text: &str, open: bool, width: u16, expanded: bool) -> Vec<Line<'static>> {
    let label = if open { "Thinking…" } else { "Thought" };
    let mut head = vec![Span::styled(format!("◇ {label}"), theme::THOUGHT)];
    if !expanded {
        if !open {
            head.push(Span::styled(" (ctrl+o to expand)", theme::DIM));
        }
        return vec![Line::from(head)];
    }
    let mut lines = vec![Line::from(head)];
    let body = styled(sub_render::plain(text, width), theme::THOUGHT);
    lines.extend(hang(body, Span::raw("  "), "  "));
    lines
}

/// A command of the user. While it runs, the end of its output shows.
fn command(shell: &Shell, width: u16, expanded: bool) -> Vec<Line<'static>> {
    let inner = width.saturating_sub(2).max(1);
    let mut lines = hang(
        sub_render::plain(&shell.command, inner),
        Span::styled("! ", theme::SHELL),
        "  ",
    );
    let running = shell.state == ShellState::Running;
    let inner = width.saturating_sub(5).max(1);
    let mut body = Vec::new();
    let note = match &shell.state {
        ShellState::Running => Some(("Running… · esc to stop".to_string(), theme::DIM)),
        ShellState::Exited(Some(0)) if shell.output.trim().is_empty() => {
            Some(("No output".to_string(), theme::DIM))
        }
        ShellState::Exited(Some(0)) => None,
        ShellState::Exited(Some(code)) => Some((format!("Exit code {code}"), theme::ERROR)),
        ShellState::Exited(None) => Some(("Ended by a signal".to_string(), theme::ERROR)),
        ShellState::Stopped => Some(("Stopped".to_string(), theme::WARN)),
        ShellState::Failed(error) => Some((error.clone(), theme::ERROR)),
    };
    if running && !expanded {
        let text = shell.output.trim_end();
        let from = text
            .rmatch_indices('\n')
            .nth(OUTPUT_PREVIEW - 1)
            .map_or(0, |(at, _)| at + 1);
        let tail: Vec<String> = text[from..]
            .lines()
            .map(|line| line.chars().take(PREVIEW_LINE_CHARS).collect())
            .collect();
        let mut rows = match tail.is_empty() {
            true => Vec::new(),
            false => sub_render::ansi(&tail.join("\n"), inner),
        };
        rows.drain(..rows.len().saturating_sub(OUTPUT_PREVIEW));
        body = rows;
    } else {
        if shell.cut && expanded {
            body.push(Line::styled("… (the start is not kept)", theme::DIM));
        }
        output(&shell.output, inner, expanded, &mut body);
    }
    if let Some((text, style)) = note {
        body.extend(styled(sub_render::plain(&text, inner), style));
    }
    if !body.is_empty() {
        lines.extend(hang(body, Span::styled("  └─ ", theme::DIM), "     "));
    }
    lines
}

/// Command output; folded, only its first rows are laid out.
fn output(text: &str, width: u16, expanded: bool, body: &mut Vec<Line<'static>>) {
    let text = text.trim_end_matches(['\n', '\r']);
    if text.is_empty() {
        return;
    }
    if expanded {
        body.extend(sub_render::ansi(text, width));
        return;
    }
    let total = text.lines().count();
    let head: Vec<String> = text
        .lines()
        .take(OUTPUT_PREVIEW)
        .map(|line| line.chars().take(PREVIEW_LINE_CHARS).collect())
        .collect();
    let mut rows = sub_render::ansi(&head.join("\n"), width);
    let cut = rows.len() > OUTPUT_PREVIEW;
    rows.truncate(OUTPUT_PREVIEW);
    body.extend(rows);
    if total > OUTPUT_PREVIEW {
        body.push(more(total - OUTPUT_PREVIEW, width));
    } else if cut {
        body.push(unfold("…".to_string(), width));
    }
}

pub fn more(hidden: usize, width: u16) -> Line<'static> {
    unfold(format!("… +{hidden} {}", plural(hidden)), width)
}

/// Says how to see what was left out, if there is room for it.
pub fn unfold(mut text: String, width: u16) -> Line<'static> {
    const HOW: &str = " (ctrl+o to expand)";
    if crate::editor::columns(&text) + crate::editor::columns(HOW) <= width {
        text.push_str(HOW);
    }
    Line::styled(crate::view::cut(&text, width), theme::DIM)
}

fn plural(count: usize) -> &'static str {
    if count == 1 { "line" } else { "lines" }
}

/// Most steps of a live checklist; notes say how many more there are.
const LIVE_STEPS: usize = 7;

/// A checklist in the conversation: one row, or every step.
fn plan(steps: &[Step], width: u16, expanded: bool) -> Vec<Line<'static>> {
    let mut head = vec![
        Span::styled("◇ ", theme::ACCENT),
        Span::styled("Plan  ", theme::BOLD),
    ];
    head.extend(cards::progress(steps, width.saturating_sub(8)));
    let mut lines = vec![Line::from(head)];
    if expanded {
        let room = width.saturating_sub(4).max(1);
        for step in steps {
            let (mark, style) = step_mark(step);
            lines.extend(hang(
                styled(sub_render::plain(&step.text, room), style),
                Span::styled(format!("  {mark} "), style),
                "    ",
            ));
        }
    }
    lines
}

/// The checklist under the status line, in at most `rows` rows: the steps
/// around the one being worked on.
pub fn live_steps(steps: &[Step], width: u16, rows: usize) -> Vec<Line<'static>> {
    let mut size = steps.len().min(LIVE_STEPS).min(rows);
    // The notes need room too.
    if size < steps.len() {
        size = size.min(rows.saturating_sub(2)).max(1);
    }
    let active = steps
        .iter()
        .position(|step| step.state == StepState::Active)
        .or_else(|| steps.iter().position(|step| !step.over()))
        .unwrap_or(steps.len());
    // The step before it shows what was just done.
    let before = usize::from(size > 1);
    let start = active
        .saturating_sub(before)
        .min(steps.len().saturating_sub(size));
    let after = steps.len() - start - size;
    let room = width.saturating_sub(4);
    let note = |text: String| (Span::styled(text, theme::DIM), None);
    let mut parts = Vec::new();
    if start > 0 && rows > size {
        parts.push(note(format!("… {start} earlier")));
    }
    for step in &steps[start..start + size] {
        let (mark, style) = step_mark(step);
        let text = crate::view::cut(&crate::choices::one_line(&step.text), room);
        parts.push((Span::styled(mark, style), Some(Span::styled(text, style))));
    }
    if after > 0 && rows > parts.len() {
        parts.push(note(format!("… {after} more")));
    }
    let lines = parts.into_iter().enumerate().map(|(row, (mark, text))| {
        let lead = if row == 0 { "└ " } else { "  " };
        let mut spans = vec![Span::styled(lead, theme::RULE), mark];
        if let Some(text) = text {
            spans.extend([Span::raw(" "), text]);
        }
        Line::from(spans)
    });
    lines.collect()
}

fn step_mark(step: &Step) -> (&'static str, Style) {
    match step.state {
        StepState::Pending => ("○", Style::new()),
        StepState::Active => ("●", theme::SELECTED),
        StepState::Done => ("✓", theme::DIM),
        StepState::Skipped => ("–", theme::DIM),
        StepState::Failed => ("✗", theme::ERROR),
        StepState::Stopped => ("○", theme::DIM),
    }
}

/// A labelled part of a tool call, e.g. its input.
pub fn section(label: &'static str, text: &str, width: u16) -> Vec<Line<'static>> {
    let mut lines = vec![Line::styled(label, theme::DIM)];
    let inner = width.saturating_sub(2).max(1);
    lines.extend(hang(sub_render::plain(text, inner), Span::raw("  "), "  "));
    lines
}

/// JSON for people: `key: value` lines for an object, strings unquoted.
pub fn value_text(value: &serde_json::Value) -> String {
    use serde_json::Value;
    let one = |value: &Value| match value {
        Value::String(text) => text.clone(),
        other => serde_json::to_string_pretty(other).unwrap_or_default(),
    };
    match value {
        Value::Object(map) if !map.is_empty() => map
            .iter()
            .map(|(key, value)| {
                let text = one(value);
                if text.contains('\n') {
                    format!("{key}:\n{text}")
                } else {
                    format!("{key}: {text}")
                }
            })
            .collect::<Vec<_>>()
            .join("\n"),
        other => one(other),
    }
}

pub fn styled(lines: Vec<Line<'static>>, style: Style) -> Vec<Line<'static>> {
    lines
        .into_iter()
        .map(|line| line.patch_style(style))
        .collect()
}

/// Puts `first` before the first line and `rest` before the others.
pub fn hang(
    lines: Vec<Line<'static>>,
    first: Span<'static>,
    rest: &'static str,
) -> Vec<Line<'static>> {
    if lines.is_empty() {
        return vec![Line::from(first)];
    }
    lines
        .into_iter()
        .enumerate()
        .map(|(index, mut line)| {
            let lead = if index == 0 {
                first.clone()
            } else {
                Span::raw(rest)
            };
            // The line's own style must not colour the marker.
            let style = line.style;
            for span in &mut line.spans {
                span.style = style.patch(span.style);
            }
            line.style = Style::new();
            line.spans.insert(0, lead);
            line
        })
        .collect()
}
