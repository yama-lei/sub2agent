//! One conversation block as styled lines.

use acp_client::schema as acp;
use ratatui::style::Style;
use ratatui::text::{Line, Span};
use sub_core::{BlockKind, NoticeLevel, Shell, ShellState};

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
        BlockKind::Plan(entries) => plan(entries, width, None),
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
        BlockKind::Tool(_) | BlockKind::Shell(_) | BlockKind::Thought { .. }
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

/// Transcript checklists show every item. A pinned checklist starts near
/// the active step, retaining its heading and progress even when cropped.
pub fn plan(entries: &[acp::PlanEntry], width: u16, limit: Option<usize>) -> Vec<Line<'static>> {
    use acp::PlanEntryStatus::{Completed, InProgress};
    let completed = entries
        .iter()
        .filter(|entry| entry.status == Completed)
        .count();
    let mut lines = vec![Line::from(vec![
        Span::styled("◇ ", theme::ACCENT),
        Span::styled("Plan  ", theme::BOLD),
    ])];
    lines[0]
        .spans
        .extend(cards::progress(completed, entries.len()));
    let mut start = 0;
    if let Some(limit) = limit {
        let active = entries
            .iter()
            .position(|e| e.status == InProgress)
            .or_else(|| entries.iter().position(|e| e.status != Completed))
            .unwrap_or(entries.len());
        let room = limit.saturating_sub(1);
        start = active
            .saturating_sub(room / 3)
            .min(entries.len().saturating_sub(room));
    }
    for entry in &entries[start..] {
        let (mark, style) = match entry.status {
            Completed => ("  ✓ ", theme::DIM),
            InProgress => ("  ❯ ", theme::SELECTED),
            _ => ("  ○ ", Style::new()),
        };
        let room = width.saturating_sub(4);
        if let Some(limit) = limit {
            if lines.len() == limit {
                break;
            }
            let text = crate::view::cut(&crate::choices::one_line(&entry.content), room);
            lines.push(Line::styled(format!("{mark}{text}"), style));
        } else {
            lines.extend(hang(
                styled(sub_render::plain(&entry.content, room.max(1)), style),
                Span::styled(mark, style),
                "    ",
            ));
        }
    }
    lines
}

/// The step of a checklist that is being worked on, in one row.
pub fn step(entries: &[acp::PlanEntry], width: u16) -> Option<Line<'static>> {
    use acp::PlanEntryStatus::{Completed, InProgress};
    let active = entries.iter().find(|entry| entry.status == InProgress)?;
    let done = entries.iter().filter(|e| e.status == Completed).count();
    let mut spans = vec![Span::styled("◇ ", theme::ACCENT)];
    spans.extend(cards::progress(done, entries.len()));
    let used = spans.iter().map(Span::width).sum::<usize>() + 4;
    let room = width.saturating_sub(u16::try_from(used).unwrap_or(u16::MAX));
    let text = crate::view::cut(&crate::choices::one_line(&active.content), room);
    spans.push(Span::styled(format!("  ❯ {text}"), theme::SELECTED));
    Some(Line::from(spans))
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
