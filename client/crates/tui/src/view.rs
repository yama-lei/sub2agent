//! Puts the state on the screen.

use std::time::Instant;

use acp_client::schema as acp;
use ratatui::Frame;
use ratatui::layout::{Position, Rect};
use ratatui::style::Style;
use ratatui::text::{Line, Span};
use sub_core::{Phase, Queued, Session};
use unicode_segmentation::UnicodeSegmentation;
use unicode_width::UnicodeWidthStr;

use crate::app::{App, Places, Stage};
use crate::choices::one_line;
use crate::modes::{Modes, option_name};
use crate::{editor, logos, menu, theme};

/// The status of an agent that is at work.
const WORKING: &str = "Working…";
const SPINNER: [&str; 8] = ["⠋", "⠙", "⠹", "⠸", "⠴", "⠦", "⠧", "⠇"];
const QUEUE_ROWS: usize = 3;
const MENU_ROWS: u16 = 8;
/// Rows of the conversation that stay visible above a long question.
const CONTEXT_ROWS: u16 = 4;

pub fn draw(app: &mut App, frame: &mut Frame<'_>, now: Instant) {
    let screen = frame.area();
    app.places = Places::default();
    if screen.is_empty() {
        if let Some(open) = &mut app.dialog {
            open.guard.resized();
        }
        return;
    }
    // Built from the bottom up; the conversation gets what is left.
    let mut rest = screen;
    if app.dialog.is_some() {
        draw_dialog(app, frame, &mut rest, now);
    } else if app.page.is_some() {
        draw_page(app, frame, &mut rest);
    } else if app.reading.is_some() {
        draw_reading(app, frame, &mut rest);
    } else {
        draw_footer(app, frame, &mut rest);
        draw_composer(app, frame, &mut rest);
        if app.search.is_some() {
            let lines = app.search_lines(rest.width, usize::from(MENU_ROWS) + 1);
            let area = take(&mut rest, u16::try_from(lines.len()).unwrap_or(0));
            put(frame, area, &lines);
        } else {
            draw_menu(app, frame, &mut rest);
        }
        draw_queue(app, frame, &mut rest);
        let plan = draw_plan(app, frame, &mut rest);
        draw_status(app, frame, &mut rest, now, plan);
    }
    let header = header(app, rest.width);
    app.transcript.scene = app.scene(now);
    let blocks = app.session.as_ref().unwrap_or(&app.lobby).blocks();
    app.transcript
        .draw(rest, frame.buffer_mut(), &header, blocks);
    app.screen.clone_from(frame.buffer_mut());
    app.selection.paint(frame.buffer_mut());
    crate::look::paint(app.look, frame.buffer_mut());
}

/// The footer of the transcript mode.
fn draw_reading(app: &App, frame: &mut Frame<'_>, rest: &mut Rect) {
    let Some(reading) = &app.reading else {
        return;
    };
    let area = take(rest, 1);
    let mark = one_line(&app.transcript.mark);
    let (text, style) = match (&reading.typing, reading.found) {
        (Some(query), _) => {
            let shown = tail(&one_line(query), area.width.saturating_sub(2));
            let text = format!("/{shown}");
            let x = area.x + editor::columns(&text).min(area.width.saturating_sub(1));
            frame.set_cursor_position(Position { x, y: area.y });
            (text, Style::new())
        }
        (None, Some(false)) => (
            format!("Not found: \"{mark}\" · / search · q to go back"),
            theme::WARN,
        ),
        (None, Some(true)) => (
            format!("\"{mark}\" · n next · N previous · / search · q to go back"),
            theme::DIM,
        ),
        (None, None) => (
            if area.width >= 66 {
                "Transcript · / search · { } prompts · j/k scroll · ? keys · q back"
            } else {
                "Transcript · / search · ? keys · q back"
            }
            .to_string(),
            theme::DIM,
        ),
    };
    put(frame, area, &[Line::styled(cut(&text, area.width), style)]);
}

/// The agent's checklist: under the status line while it works, or the last
/// one if Ctrl+T asks for it. True if it hangs from the status line.
fn draw_plan(app: &App, frame: &mut Frame<'_>, rest: &mut Rect) -> bool {
    if rest.height < 8 || !app.shows_plan() {
        return false;
    }
    let live = app.live_steps();
    let last = || {
        let mut blocks = app.blocks().iter().rev();
        blocks.find_map(|block| match &block.kind {
            sub_core::BlockKind::Plan(steps) => Some(steps.as_slice()),
            _ => None,
        })
    };
    let rows = usize::from(rest.height / 3);
    let mut lines = match live.or_else(last) {
        Some(steps) if live.is_some() => crate::blocks::live_steps(steps, rest.width, rows),
        Some(steps) => {
            let mut head = vec![Span::styled("◇ ", theme::ACCENT)];
            head.extend(crate::cards::progress(steps, rest.width.saturating_sub(2)));
            let mut lines = vec![Line::from(head)];
            lines.extend(crate::blocks::live_steps(steps, rest.width, rows));
            lines
        }
        None => vec![Line::styled(
            "  No checklist yet (ctrl+t hides this)",
            theme::DIM,
        )],
    };
    // Apart from the composer, like the status line itself.
    lines.push(Line::default());
    let area = take(rest, u16::try_from(lines.len()).unwrap_or(u16::MAX));
    put(frame, area, &lines);
    live.is_some()
}

/// Cuts `rows` off the bottom of `rest`.
fn take(rest: &mut Rect, rows: u16) -> Rect {
    let rows = rows.min(rest.height);
    rest.height -= rows;
    Rect {
        y: rest.bottom(),
        height: rows,
        ..*rest
    }
}

fn put(frame: &mut Frame<'_>, area: Rect, lines: &[Line<'static>]) {
    for (y, line) in (area.y..area.bottom()).zip(lines) {
        frame.buffer_mut().set_line(area.x, y, line, area.width);
    }
}

fn rule(width: u16) -> String {
    "─".repeat(usize::from(width))
}

/// Cuts at terminal cell boundaries, keeping graphemes such as emoji whole.
pub fn cut(text: &str, width: u16) -> String {
    clipped(text, width, false)
}

/// Keep the tail of a path or the text next to a search cursor.
pub fn tail(text: &str, width: u16) -> String {
    clipped(text, width, true)
}

fn clipped(text: &str, width: u16, suffix: bool) -> String {
    if width == 0 {
        return String::new();
    }
    let width = usize::from(width);
    let mut used = 0;
    let mut keep = 0;
    let mut glyphs = text.graphemes(true);
    while let Some(glyph) = if suffix {
        glyphs.next_back()
    } else {
        glyphs.next()
    } {
        used += glyph.width();
        if used > width {
            return if suffix {
                format!("…{}", &text[text.len() - keep..])
            } else {
                format!("{}…", &text[..keep])
            };
        }
        // Reserve space for an ellipsis only if truncation is necessary.
        if used < width {
            keep += glyph.len();
        }
    }
    text.to_string()
}

/// A selected agent and the machine its process runs on. A generic ACP
/// connection may have no trusted placement information.
fn agent_label(app: &App, width: u16) -> String {
    if let Some((name, cloud)) = app.agent_label() {
        let place = if cloud { " · cloud" } else { " · local" };
        let room = width.saturating_sub(editor::columns(place));
        if room >= 2 {
            return format!("{}{place}", cut(&one_line(name), room));
        }
        return cut(&one_line(name), width);
    }
    cut(&one_line(&app.agent_name()), width)
}

/// Keep agent placement and title by the prompt when the transcript has
/// scrolled beyond the opening header.
fn titled_rule(app: &App, width: u16) -> Line<'static> {
    let title = app.session.as_ref().and_then(Session::title);
    let title = cut(&one_line(title.unwrap_or("")), width / 2);
    let mut spans = Vec::new();
    let mut room = width;
    if width >= 22 && app.agent_label().is_some() {
        let agent = agent_label(app, (width / 2).min(36));
        spans.push(Span::styled("── ", theme::RULE));
        spans.push(Span::styled(format!("{agent} "), theme::SELECTED));
        room -= editor::columns(&agent) + 4;
    }
    let title = cut(&title, room.saturating_sub(6));
    if title.is_empty() {
        spans.push(Span::styled(rule(room), theme::RULE));
    } else {
        spans.push(Span::styled(
            rule(room - editor::columns(&title) - 4),
            theme::RULE,
        ));
        spans.push(Span::styled(format!(" {title} ──"), theme::DIM));
    }
    Line::from(spans)
}

fn header(app: &App, width: u16) -> Vec<Line<'static>> {
    // The logo yields to the path on narrow screens.
    let Some(logo) = app.known_agent().map(|a| a.logo).filter(|_| width >= 48) else {
        return header_text(app, width, "◈ ", "  ");
    };
    let room = width - logos::width(logo) - 2;
    let mut text = header_text(app, room, "", "").into_iter();
    logos::lines(logo)
        .map(|mut line| {
            if let Some(text) = text.next() {
                line.push_span(Span::raw("  "));
                line.spans.extend(text.spans);
            }
            line
        })
        .collect()
}

fn header_text(app: &App, width: u16, mark: &str, indent: &str) -> Vec<Line<'static>> {
    let home = std::env::home_dir();
    let cwd = match home.and_then(|home| app.cwd.strip_prefix(home).ok()) {
        Some(path) if path.as_os_str().is_empty() => "~".to_string(),
        Some(path) => format!("~{}{}", std::path::MAIN_SEPARATOR, path.display()),
        None => app.cwd.display().to_string(),
    };
    let prefix = if width >= 32 {
        format!("{indent}Local workspace  ")
    } else {
        indent.to_string()
    };
    let cwd = tail(
        &one_line(&cwd),
        width.saturating_sub(editor::columns(&prefix)),
    );
    let mut brand = Line::from(vec![Span::styled(format!("{mark}sub"), theme::SELECTED)]);
    let launching = app.stage == Stage::Picking && app.page.is_some();
    if !launching {
        // Behind the Local Host the connection itself only names the Host.
        let peer = app
            .agent_label()
            .map_or_else(|| app.agent_name(), |(name, _)| name.to_string());
        let peer = cut(&one_line(&peer), width.saturating_sub(10));
        if !peer.is_empty() {
            brand.push_span(Span::styled(format!("  /  {peer}"), theme::BOLD));
        }
    }
    let version = option_env!("SUB2AGENT_VERSION").unwrap_or("dev");
    let version = cut(&one_line(version), 20);
    let gap = usize::from(width).saturating_sub(brand.width() + version.width());
    if gap >= 3 {
        brand.push_span(Span::styled(
            format!("{}{version}", " ".repeat(gap)),
            theme::DIM,
        ));
    }
    vec![
        brand,
        Line::from(vec![Span::styled(prefix, theme::DIM), Span::raw(cwd)]),
    ]
}

fn draw_status(app: &App, frame: &mut Frame<'_>, rest: &mut Rect, now: Instant, plan: bool) {
    let seconds = now.saturating_duration_since(app.since).as_secs();
    let time = if seconds < 60 {
        format!("{seconds}s")
    } else {
        format!("{}m {}s", seconds / 60, seconds % 60)
    };
    // The server holds a session back until one of its accounts is free.
    let opening = matches!(app.stage, Stage::Connecting | Stage::Opening);
    let time = if opening && seconds >= 8 && app.opens_cloud() {
        format!("{time} · may be waiting for a free account")
    } else {
        time
    };
    let lost = app
        .session
        .as_ref()
        .and_then(Session::host_status)
        .filter(|s| s.lost());
    let offline = app
        .session
        .as_ref()
        .and_then(Session::host_status)
        .is_some_and(|s| s.connection.is_some());
    let (text, note) = match (app.stage, app.phase()) {
        _ if app.shell_running() => (
            "Running command…".to_string(),
            format!("{time} · esc to stop"),
        ),
        (Stage::Connecting, _) => {
            let name = app
                .target_name()
                .map_or_else(|| agent_label(app, 40), |name| cut(&one_line(name), 40));
            (
                format!("Starting {name}…"),
                if app.target_name().is_some() {
                    format!("{time} · esc to cancel")
                } else {
                    time
                },
            )
        }
        (Stage::Opening, _) => ("Opening a session…".to_string(), time),
        (_, Phase::Running) if lost.is_some() => (
            "Reconnecting…".to_string(),
            match lost.and_then(|s| s.waiting.as_deref()) {
                Some(why) => format!("{time} · esc to take the message back · {}", one_line(why)),
                None => format!("{time} · esc to take the message back"),
            },
        ),
        (_, Phase::Idle) if lost.is_some() => {
            let why = lost.and_then(|s| s.interruption.as_deref());
            let text = format!(
                "{}. Your next message resumes it.",
                one_line(why.unwrap_or("The agent is not connected")).trim_end_matches('.')
            );
            let mut lines = sub_render::plain(&text, rest.width);
            // Without room for all of it, what to do now comes first.
            if lines.len() > usize::from(rest.height / 3).max(1) {
                lines = vec![Line::raw("Your next message resumes this conversation.")];
            }
            let rows = u16::try_from(lines.len()).unwrap_or(1);
            let area = take(rest, rows + u16::from(rest.height > 6));
            return put(frame, area, &crate::blocks::styled(lines, theme::WARN));
        }
        (_, Phase::Idle) if offline => {
            let text = "The connection to the server was lost. Reconnecting…";
            let area = take(rest, if rest.height > 6 { 2 } else { 1 });
            return put(frame, area, &[Line::styled(text, theme::WARN)]);
        }
        (_, Phase::Running) if offline => (
            "Reconnecting to the server…".to_string(),
            format!("{time} · esc to interrupt"),
        ),
        (_, Phase::Running) => (WORKING.to_string(), format!("{time} · esc to interrupt")),
        (_, Phase::Cancelling) => ("Stopping…".to_string(), time),
        _ => return,
    };
    let spinner = SPINNER[app.spinner_frame(now) % SPINNER.len()];
    let mut line = status_line(spinner, app.live_steps(), &text, &note);
    if line.width() > usize::from(rest.width) {
        // The count says that it works; any other state must be said.
        line = match app.live_steps() {
            Some(steps) if text == WORKING => status_line(spinner, Some(steps), "", &note),
            _ => status_line(spinner, None, &text, &note),
        };
    }
    // A blank row keeps it apart from the composer, if there is room.
    let rows = if rest.height > 6 && !plan { 2 } else { 1 };
    let area = take(rest, rows);
    put(frame, area, &[line]);
}

fn status_line(
    spinner: &str,
    steps: Option<&[sub_core::Step]>,
    text: &str,
    note: &str,
) -> Line<'static> {
    let mut spans = vec![Span::styled(format!("{spinner} "), theme::ACCENT)];
    if let Some(steps) = steps {
        let done = steps
            .iter()
            .filter(|step| step.state == sub_core::StepState::Done)
            .count();
        let count = format!("{done}/{} steps", steps.len());
        spans.push(Span::styled(count, theme::SELECTED));
        spans.extend(crate::cards::setbacks(steps));
        if !text.is_empty() {
            spans.push(Span::styled(" · ", theme::DIM));
        }
    }
    spans.push(Span::styled(text.to_string(), theme::ACCENT));
    spans.push(Span::styled(format!(" ({note})"), theme::DIM));
    Line::from(spans)
}

fn draw_queue(app: &App, frame: &mut Frame<'_>, rest: &mut Rect) {
    let queued = app.queued();
    if queued.is_empty() || rest.height < 4 {
        return;
    }
    let width = rest.width.saturating_sub(4);
    let mut lines: Vec<_> = queued
        .iter()
        .take(QUEUE_ROWS)
        .map(|entry| {
            let (mark, text) = match entry {
                Queued::Message(message) => ('❯', message.text.as_str()),
                Queued::Shell(command) => ('!', command.as_str()),
            };
            Line::styled(
                format!("  {mark} {}", cut(&one_line(text), width)),
                theme::DIM,
            )
        })
        .collect();
    let more = queued.len().saturating_sub(QUEUE_ROWS);
    let paused = app
        .session
        .as_ref()
        .is_some_and(|session| session.queue_paused());
    let mut note = if app.stage == Stage::Failed {
        "    not sent · ↑ to edit".to_string()
    } else if paused {
        "    not sent · enter to send · ↑ to edit".to_string()
    } else {
        "    queued · ↑ to edit".to_string()
    };
    if more > 0 {
        note.insert_str(4, &format!("+{more} more · "));
    }
    lines.push(Line::styled(
        note,
        if paused { theme::WARN } else { theme::DIM },
    ));
    let area = take(rest, u16::try_from(lines.len()).unwrap_or(u16::MAX));
    put(frame, area, &lines);
}

fn draw_composer(app: &mut App, frame: &mut Frame<'_>, rest: &mut Rect) {
    let width = rest.width.saturating_sub(2).max(1);
    let total = app.composer.editor.rows(width).len().max(1);
    let (row, column) = app.composer.editor.cursor(width);
    let most = usize::from(rest.height.saturating_sub(2) / 2).max(1);
    let height = total.min(most);
    let with_rules = rest.height >= 4;
    let line = [Line::styled(rule(rest.width), theme::RULE)];
    if with_rules {
        let area = take(rest, 1);
        put(frame, area, &line);
    }
    let area = take(rest, u16::try_from(height).unwrap_or(1));
    if with_rules {
        let top = take(rest, 1);
        put(frame, top, &[titled_rule(app, rest.width)]);
    }
    if area.is_empty() {
        return;
    }
    // The cursor row stays in view; the last rows fill the field.
    let scroll = app
        .composer_scroll
        .min(total - height)
        .clamp((row + 1).saturating_sub(height), row);
    app.composer_scroll = scroll;

    let ranges: Vec<_> = app
        .composer
        .editor
        .rows(width)
        .iter()
        .skip(scroll)
        .take(height)
        .cloned()
        .collect();
    let text = app.composer.editor.text();
    let shell = app.composer.shell;
    let (mark, mark_style) = if shell {
        ("! ", theme::SHELL)
    } else {
        ("❯ ", theme::ACCENT)
    };
    let known = if shell {
        None
    } else {
        menu::highlight(app.known(), text)
    };
    let name = known.as_ref().map_or(0, |(length, _)| *length);
    let mut lines: Vec<_> = ranges
        .into_iter()
        .enumerate()
        .map(|(index, range)| {
            let lead = if scroll + index == 0 { mark } else { "  " };
            let split = name.clamp(range.start, range.end);
            Line::from(vec![
                Span::styled(lead, mark_style),
                Span::styled(text[range.start..split].to_string(), theme::ASK),
                Span::raw(text[split..range.end].to_string()),
            ])
        })
        .collect();
    if let Some((_, Some(hint))) = known
        && let Some(line) = lines.last_mut()
    {
        let used = u16::try_from(line.width()).unwrap_or(u16::MAX);
        // One column stays free for the cursor at the end of the text.
        let room = area.width.saturating_sub(used);
        line.push_span(Span::styled(cut(&one_line(&hint), room), theme::DIM));
    }
    if text.is_empty() && shell {
        lines = vec![Line::from(vec![
            Span::styled(mark, mark_style),
            Span::styled("Run a command in this folder", theme::DIM),
        ])];
    } else if text.is_empty() && app.blocks().is_empty() && app.stage != Stage::Failed {
        lines = vec![Line::from(vec![
            Span::styled("❯ ", theme::ACCENT),
            Span::styled("Type a message and press enter", theme::DIM),
        ])];
    }
    put(frame, area, &lines);
    app.places = Places {
        composer: Rect {
            x: area.x + 2.min(area.width),
            width: area.width.saturating_sub(2),
            ..area
        },
        composer_scroll: scroll,
        ..Places::default()
    };
    let x = (area.x + 2 + column).min(area.right() - 1);
    let y = area.y + u16::try_from(row - scroll).unwrap_or(0);
    frame.set_cursor_position(Position { x, y });
}

/// Commands or values to choose from, with the selected one in view.
fn draw_menu(app: &mut App, frame: &mut Frame<'_>, rest: &mut Rect) {
    let Some((entries, at)) = app.menu_entries() else {
        return;
    };
    let count = u16::try_from(entries.len()).unwrap_or(u16::MAX);
    // Something of the conversation stays visible, if there is room.
    let area = take(
        rest,
        count
            .min(MENU_ROWS)
            .min(rest.height.saturating_sub(2).max(1)),
    );
    if area.is_empty() {
        return;
    }
    let rows = usize::from(area.height);
    let scroll = app.menu.scroll.min(entries.len() - rows).clamp(
        (at.min(entries.len() - 1) + 1).saturating_sub(rows),
        at.min(entries.len() - 1),
    );
    app.menu.scroll = scroll;
    app.places.menu = area;

    let label = |entry: &menu::Entry| {
        let mark = if entry.current { " ✔" } else { "" };
        format!("{}{mark}", one_line(&entry.label))
    };
    let widest = entries.iter().map(|e| editor::columns(&label(e))).max();
    let column = widest.unwrap_or(0).min(area.width / 2);
    let lines: Vec<_> = entries
        .iter()
        .enumerate()
        .skip(scroll)
        .take(rows)
        .map(|(index, entry)| {
            let name = cut(&label(entry), column);
            let gap = usize::from(column.saturating_sub(editor::columns(&name))) + 2;
            let about = cut(
                &one_line(&entry.about),
                area.width.saturating_sub(column + 6),
            );
            let style = if index == at {
                theme::SELECTED
            } else {
                theme::DIM
            };
            Line::styled(format!("  {name}{}{about}", " ".repeat(gap)), style)
        })
        .collect();
    put(frame, area, &lines);
}

pub const SHORTCUTS: [(&str, &str); 26] = [
    ("enter", "send, or queue while the agent works"),
    (
        "ctrl+enter, ctrl+x ctrl+s",
        "send now, interrupting the agent",
    ),
    ("shift+enter, ctrl+j, \\ enter", "new line"),
    ("/", "commands; ↑ / ↓ and enter choose, tab completes"),
    ("!", "shell mode: run a command here"),
    ("esc", "stop the agent; twice: clear the text"),
    ("↑ / ↓", "take back queued messages; history"),
    ("ctrl+r", "search the history"),
    ("ctrl+s", "stash the prompt, or bring it back"),
    ("ctrl+g, ctrl+x ctrl+e", "edit the prompt in $EDITOR"),
    ("ctrl+v", "paste an image"),
    ("alt+p", "choose a model, keeping the prompt"),
    ("alt+s", "switch sessions on the Local Host"),
    ("shift+tab", "change the mode"),
    ("ctrl+o", "transcript · / search · { } prompts · ? keys"),
    ("ctrl+t", "show or hide the checklist"),
    ("pgup / pgdn, wheel", "scroll; click a block to fold it"),
    ("ctrl+home / ctrl+end", "top / newest output"),
    ("ctrl+_ / alt+z", "undo / redo"),
    ("ctrl+z", "suspend; fg comes back"),
    (
        "ctrl+w / ctrl+u / ctrl+k",
        "delete word / to start / to end",
    ),
    ("ctrl+y, alt+y", "insert what was deleted; older"),
    ("ctrl+l", "redraw"),
    (
        "drag, double click",
        "select and copy; shift+drag: the terminal's own",
    ),
    ("ctrl+click", "open a link"),
    ("ctrl+c or ctrl+d twice", "quit"),
];

fn draw_footer(app: &App, frame: &mut Frame<'_>, rest: &mut Rect) {
    if rest.height < 3 {
        return;
    }
    if app.help {
        let lines: Vec<_> = SHORTCUTS
            .iter()
            .map(|(keys, what)| Line::styled(format!("  {keys:<30}{what}"), theme::DIM))
            .collect();
        let rows = u16::try_from(lines.len()).unwrap_or(0);
        let area = take(rest, rows.min(rest.height.saturating_sub(4)));
        put(frame, area, &lines);
        return;
    }
    let area = take(rest, 1);
    let room = area.width.saturating_sub(4);
    let vim = match app.vim.as_ref().map(|vim| vim.mode) {
        _ if app.composer.shell || app.hint.is_some() => "",
        Some(crate::vim::Mode::Insert) => "-- INSERT -- ",
        Some(crate::vim::Mode::Normal) => "-- NORMAL -- ",
        None => "",
    };
    let mut line = Line::from(vec![Span::raw("  "), Span::styled(vim, theme::ASK)]);
    let room = room.saturating_sub(editor::columns(vim));
    let modes = app.session.as_ref().and_then(Modes::of);
    let mut help = "";
    if let Some(hint) = &app.hint {
        line.push_span(Span::styled(cut(&one_line(&hint.text), room), hint.style));
    } else if app.composer.shell {
        line.push_span(Span::styled(
            "! for shell mode · esc to leave",
            theme::SHELL,
        ));
    } else if let Some((name, confirmed)) = modes.as_ref().and_then(|m| app.switch.shown(m)) {
        let name = cut(&one_line(name), (room / 2).max(10));
        let wait = if confirmed { "" } else { "…" };
        line.push_span(Span::styled(format!("{name}{wait}"), theme::ACCENT));
        help = " (shift+tab) · ? for shortcuts";
    } else {
        help = "? for shortcuts";
    }

    // Reserve room for the model and context before offering shortcuts.
    let space = usize::from(area.width).saturating_sub(line.width() + 4);
    let right = settings(app, space);
    let gap = space.saturating_sub(right.width());
    if help.width() <= gap {
        line.push_span(Span::styled(help, theme::DIM));
    } else if !help.is_empty() && gap >= 18 {
        line.push_span(Span::styled(" · ? for shortcuts", theme::DIM));
    }
    let pad = usize::from(area.width).saturating_sub(line.width() + right.width() + 2);
    line.push_span(Span::raw(" ".repeat(pad)));
    line.spans.extend(right.spans);
    put(frame, area, &[line]);
}

/// Keep the selected model on narrow screens, and distinguish missing usage
/// data from a real zero. Lower-priority details yield before the model.
fn settings(app: &App, room: usize) -> Line<'static> {
    let Some(session) = &app.session else {
        return Line::default();
    };
    let option = |category| {
        option_name(session, &category)
            .map(|name| one_line(&name))
            .unwrap_or_default()
    };
    let model = option(acp::SessionConfigOptionCategory::Model);
    let effort = option(acp::SessionConfigOptionCategory::ThoughtLevel);
    let share = session
        .usage()
        .and_then(|u| u.used.saturating_mul(100).checked_div(u.size));
    let mut line = Line::default();
    if !model.is_empty() && room >= 4 {
        line.push_span(Span::raw(cut(
            &model,
            u16::try_from(room).unwrap_or(u16::MAX),
        )));
    }
    let available = room.saturating_sub(line.width());
    let mut context = String::new();
    if let Some(share) = share {
        let separator = usize::from(!model.is_empty()) * 3;
        for text in [
            format!("{share}% context used"),
            format!("{share}% ctx"),
            format!("{share}%"),
        ] {
            if text.width() + separator <= available {
                context = text;
                break;
            }
        }
    }
    let mut append = |value: String, style| {
        if value.is_empty() {
            return;
        }
        if !line.spans.is_empty() {
            line.push_span(Span::styled(" · ", theme::DIM));
        }
        line.push_span(Span::styled(value, style));
    };
    let gaps = (usize::from(!model.is_empty()) + usize::from(!context.is_empty())) * 3;
    if effort.width() + context.width() + gaps <= available {
        append(effort, theme::DIM);
    }
    let usage_style = if share.is_some_and(|percent| percent >= 85) {
        theme::WARN
    } else {
        theme::DIM
    };
    append(context, usage_style);
    line
}

/// The launcher is the sole page without a transcript behind it. Keep the
/// workspace, search and suggestions together in a single reading column.
/// While filtering, the top stays still even when only one result remains.
fn draw_page(app: &mut App, frame: &mut Frame<'_>, rest: &mut Rect) {
    let launching = app.stage == Stage::Picking && app.blocks().is_empty();
    if launching {
        let inset = rest.width.saturating_sub(76) / 2;
        rest.x += inset;
        rest.width -= inset * 2;
    }
    let Some(page) = &mut app.page else {
        return;
    };
    let mut panel = page.panel(rest.width);
    if let Some(hint) = &app.hint {
        panel.foot[0] = Line::styled(format!(" {}", one_line(&hint.text)), hint.style);
    }
    let wanted = u16::try_from(panel.lines.len()).unwrap_or(u16::MAX);
    let mut heads = u16::try_from(panel.head.len()).unwrap_or(0);
    if launching && rest.height >= 10 {
        let space = rest.height;
        let offset = space.saturating_sub(16) / 3;
        rest.y += offset;
        rest.height = (space - offset).min(wanted.saturating_add(heads).saturating_add(6));
    }
    // On short screens sacrifice whitespace and hints before the current
    // choice. The action that Enter performs must stay visible.
    let extra = rest.height.saturating_sub(u16::from(wanted != 0));
    heads = heads.min(extra);
    let spare = extra - heads;
    let feet = spare.min(2);
    let foot = take(rest, feet);
    if feet == 1
        && panel.foot[0]
            .spans
            .iter()
            .all(|s| s.content.trim().is_empty())
    {
        put(frame, foot, &panel.foot[1..]);
    } else {
        put(frame, foot, &panel.foot);
    }
    let border = u16::from(spare > 2);
    let above = if launching && rest.height >= heads + border + 4 {
        3
    } else {
        0
    };
    let area = take(
        rest,
        wanted.min(rest.height.saturating_sub(heads + border + above)),
    );
    let head = take(rest, heads);
    put(
        frame,
        head,
        &panel.head[panel.head.len() - usize::from(heads)..],
    );
    let top = take(rest, border);
    put(frame, top, &[Line::styled(rule(top.width), theme::RULE)]);
    if let Some(column) = panel.cursor
        && !head.is_empty()
    {
        let x = head.x.saturating_add(column).min(head.right() - 1);
        frame.set_cursor_position(Position {
            x,
            y: head.bottom() - 1,
        });
    }
    if area.is_empty() {
        return;
    }
    app.places.page_area = area;
    let rows = usize::from(area.height);
    page.scroll = page.scroll.min(panel.lines.len() - rows);
    if let Some(focus) = panel.focus {
        // The heading above the first item of a section comes along.
        let lead = if rows > 1 {
            focus.saturating_sub(1)
        } else {
            focus
        };
        page.scroll = page.scroll.min(lead).max((focus + 1).saturating_sub(rows));
    }
    let visible = panel.lines.iter().skip(page.scroll).take(rows);
    for (y, (index, line)) in (area.y..).zip(visible) {
        frame.buffer_mut().set_line(area.x, y, line, area.width);
        app.places.page.extend(index.map(|index| (y, index)));
    }
    if let (Some(column), Some(focus)) = (panel.cursor, panel.focus)
        && panel.head.is_empty()
    {
        let y = area.y + u16::try_from(focus - page.scroll).unwrap_or(0);
        let x = (area.x + column).min(area.right() - 1);
        frame.set_cursor_position(Position { x, y });
    }
}

fn draw_dialog(app: &mut App, frame: &mut Frame<'_>, rest: &mut Rect, now: Instant) {
    let switch_hint = if app.managed()
        && rest.width >= 52
        && app
            .dialog
            .as_ref()
            .is_some_and(|d| matches!(d.dialog, crate::dialog::Dialog::Permission(_)))
    {
        "· alt+s sessions "
    } else {
        ""
    };
    let identity = agent_label(
        app,
        rest.width
            .saturating_sub(18 + editor::columns(switch_hint))
            .min(45),
    );
    let Some(open) = &mut app.dialog else {
        return;
    };
    // No answer can be accepted until the user can see the request and
    // the available actions. Restore the normal settling delay on resize.
    if rest.width < 10 || rest.height < 7 {
        open.guard.resized();
        let area = take(rest, 1);
        put(
            frame,
            area,
            &[Line::styled(
                " Resize to review · esc to cancel",
                theme::WARN,
            )],
        );
        return;
    }
    let width = rest.width.saturating_sub(2).max(1);
    let muted = !open.guard.open(now);
    let panel = open.dialog.panel(width, muted);

    // Border and help row, then the answers; the detail gets the rest.
    let space = usize::from(rest.height.saturating_sub(2));
    let answers_height = if panel.detail.len() + panel.answers.len() <= space {
        panel.answers.len()
    } else {
        // The detail always keeps some rows, or it could not be read at all.
        let detail_floor = panel.detail.len().min(4).min(space / 2);
        panel.answers.len().min(space - detail_floor)
    };
    let detail_space = space - answers_height;
    let roomy = detail_space
        .saturating_sub(usize::from(CONTEXT_ROWS.min(rest.height / 5)))
        .max(detail_space.min(2));
    let cropped = panel.detail.len() > roomy;
    let detail_height = panel.detail.len().min(roomy);
    // One row of a cropped detail says how to see more.
    let window = detail_height.saturating_sub(usize::from(cropped));
    open.scroll = open.scroll.min(panel.detail.len() - window);

    let what = match open.dialog {
        crate::dialog::Dialog::Questions(_) => "Question",
        _ => "Waiting",
    };
    let label = if identity.is_empty() {
        format!(" {what} ")
    } else {
        format!(" {what} · {identity} {switch_hint}")
    };
    let mut lines = vec![Line::from(vec![
        Span::styled(label.clone(), theme::WARN),
        Span::styled(
            rule(rest.width.saturating_sub(editor::columns(&label))),
            theme::RULE,
        ),
    ])];
    let pad = |line: &Line<'static>| {
        let mut line = line.clone();
        line.spans.insert(0, Span::raw(" "));
        line
    };
    lines.extend(panel.detail.iter().skip(open.scroll).take(window).map(pad));
    if cropped && detail_height > 0 {
        let below = panel.detail.len() - open.scroll - window;
        let text = if below > 0 {
            format!(" ↓ {below} more lines · pgdn/pgup to read")
        } else {
            " end · pgup to read again".to_string()
        };
        lines.push(Line::styled(text, theme::WARN));
    }
    let first = panel
        .focus
        .map_or(0, |focus| (focus + 1).saturating_sub(answers_height));
    let answers_top = lines.len();
    lines.extend(
        panel
            .answers
            .iter()
            .skip(first)
            .take(answers_height)
            .map(pad),
    );
    let help = if let Some(hint) = &app.hint {
        one_line(&hint.text)
    } else if muted {
        crate::dialog::fitting(
            width,
            &["one moment… (keys typed now answer nothing)", "one moment…"],
        )
    } else if answers_height < panel.answers.len() && open.dialog.choices().is_some() {
        crate::dialog::fitting(
            width,
            &[
                "↑↓ move · resize to see all choices · esc cancel",
                "resize to see all · esc cancel",
                "↑↓ move · esc cancel",
            ],
        )
    } else {
        panel.help
    };
    lines.push(Line::styled(format!(" {help}"), theme::DIM));

    let area = take(rest, u16::try_from(lines.len()).unwrap_or(u16::MAX));
    put(frame, area, &lines);
    for (row, digit) in open.dialog.show(first..first + answers_height) {
        let y = area.y + u16::try_from(answers_top + row - first).unwrap_or(0);
        app.places.answers.push((y, digit));
    }
    if let Some((row, column)) = panel.cursor
        && (first..first + answers_height).contains(&row)
    {
        let y = area.y + u16::try_from(answers_top + row - first).unwrap_or(0);
        let x = (area.x + 1 + column).min(area.right() - 1);
        if y < area.bottom() {
            frame.set_cursor_position(Position { x, y });
        }
    }
    open.guard.painted(now);
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn cutting_a_title_preserves_whole_emoji_sequences() {
        assert_eq!(cut("✈️ab", 2), "…");
        assert_eq!(cut("✈️ab", 3), "✈️…");
        assert_eq!(cut("e\u{301}abc", 2), "e\u{301}…");
        assert_eq!(cut("a", 0), "");
    }
}
