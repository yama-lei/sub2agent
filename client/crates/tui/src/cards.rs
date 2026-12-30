//! Tool calls: what they did and how it went.
//!
//! What a call means comes from [`Activity`], so nothing here asks which
//! agent is running. A call first becomes a [`Card`]; only `Card::draw`
//! knows the two layouts.
//!
//! What went well takes one row; what runs or failed shows why it needs a
//! look. Unfolded, everything shows.

use acp_client::schema as acp;
use ratatui::text::{Line, Span};
use sub_core::{Activity, Asked, Edited, Group, Outcome, Step, StepState, ToolCall, ToolContent};
use sub_wire::config::TuiLayout;

use crate::blocks::{hang, more, section, styled, unfold, value_text};
use crate::choices::one_line;
use crate::editor::columns;
use crate::theme;

/// Rows of output shown of a folded command: how it ended matters most.
const FAILED_ROWS: usize = 8;
const RUNNING_ROWS: usize = 5;
const TEXT_ROWS: usize = 4;
const DIFF_ROWS: usize = 24;
const INPUT_ROWS: usize = 3;
/// Narrower than this a rail costs more than it helps.
const RAIL_WIDTH: u16 = 40;
/// Enough to fill the preview rows on any screen.
const PREVIEW_LINE_CHARS: usize = 2000;

/// What a drawing depends on besides the conversation.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Scene {
    pub layout: TuiLayout,
    /// The clock of `Session::set_time`.
    pub now: u64,
    pub cwd: String,
}

#[derive(Clone, Copy)]
pub struct View<'a> {
    pub width: u16,
    pub expanded: bool,
    pub scene: &'a Scene,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum State {
    Running,
    Done,
    Failed,
    /// Some calls of a group failed.
    Mixed,
    /// Neither: the user skipped, refused or stopped it.
    Open,
}

/// One tool call or a group of them, before it is drawn.
struct Card {
    state: State,
    verb: String,
    subject: String,
    /// Of a path that does not fit, the end is kept.
    path: bool,
    facts: Vec<Span<'static>>,
    body: Vec<Line<'static>>,
}

/// Neighbouring calls of one group, or a single call.
pub fn calls(calls: &[&ToolCall], group: Option<Group>, view: View<'_>) -> Vec<Line<'static>> {
    let card = match (group, calls) {
        (Some(Group::Explore), calls) => view.explore(calls),
        (Some(Group::Agents), calls) if calls.len() > 1 => view.agents(calls),
        (_, [call, ..]) => match &call.asked {
            Some(asked) => return self::asked(asked, view),
            None => view.call(call),
        },
        (_, []) => return Vec::new(),
    };
    card.draw(view)
}

/// The answers to a question that no call shows.
pub fn asked(asked: &Asked, view: View<'_>) -> Vec<Line<'static>> {
    if asked.outcome != Outcome::Answered {
        return view.unanswered(asked).draw(view);
    }
    let rows = asked.answers.iter();
    rows.flat_map(|row| answer(&row.question, row.answer.as_deref(), view.width))
        .collect()
}

impl View<'_> {
    fn railed(self) -> bool {
        self.scene.layout == TuiLayout::Cards && self.width >= RAIL_WIDTH
    }

    /// Columns beside the rail, or the indent that replaces it.
    fn inner(self) -> u16 {
        self.width.saturating_sub(2).max(1)
    }

    /// Went well, or the user stopped it, and is not unfolded: one row says
    /// enough.
    fn quiet(self, card: &Card) -> bool {
        !self.expanded && matches!(card.state, State::Done | State::Open)
    }

    fn call(self, call: &ToolCall) -> Card {
        let mut card = match call.activity() {
            Activity::Run(run) => self.run(call, &run),
            Activity::Edit(edits) => self.edit(call, &edits),
            Activity::Read { .. } | Activity::Search { .. } => return self.explore(&[call]),
            Activity::Web(web) => self.web(call, &web),
            Activity::Agent {
                name,
                prompt,
                result,
            } => {
                let mut card = self.card(call, name.as_deref().unwrap_or("Agent"), &call.title);
                card.facts = self.agent_facts(call);
                card.body = if self.expanded {
                    self.agent_work(call, prompt.as_deref(), result.as_deref())
                } else {
                    let failed = card.state == State::Failed;
                    let rows = if failed { TEXT_ROWS } else { 1 };
                    self.agent_news(call, result.as_deref(), rows)
                };
                return card;
            }
            Activity::Ask(questions) => {
                let subject = questions.first().unwrap_or(&call.title);
                let mut card = self.card(call, "Question", subject);
                if questions.len() > 1 {
                    let more = format!("+{} more", questions.len() - 1);
                    card.facts.insert(0, Span::styled(more, theme::DIM));
                }
                if call.finished() && !self.quiet(&card) {
                    self.text(&call.output(), TEXT_ROWS, &mut card.body);
                }
                return card;
            }
            Activity::Plan(plan) => {
                let mut card = self.card(call, "Plan", "");
                self.fold(
                    sub_render::markdown(&plan, self.inner()),
                    DIFF_ROWS,
                    &mut card.body,
                );
                card
            }
            Activity::Other => return self.other(call),
        };
        let activity = call.activity();
        if self.quiet(&card) && !matches!(activity, Activity::Plan(_)) {
            return card;
        }
        // Whatever else came with it is not lost.
        let edit = matches!(activity, Activity::Edit(_));
        for content in &call.content {
            match content {
                ToolContent::Diff { path, old, new } if !edit => self.fold(
                    sub_render::diff(path, old.as_deref(), new, self.inner()),
                    DIFF_ROWS,
                    &mut card.body,
                ),
                ToolContent::Other(text) => card.body.extend(self.dim(text)),
                _ => {}
            }
        }
        card
    }

    fn card(self, call: &ToolCall, verb: &str, subject: &str) -> Card {
        let state = state(call);
        let mut facts = Vec::new();
        facts.extend(ending_of(call));
        facts.extend(self.took(&[call]));
        Card {
            state,
            verb: verb.to_string(),
            subject: subject.to_string(),
            path: false,
            facts,
            body: Vec::new(),
        }
    }

    fn run(self, call: &ToolCall, run: &sub_core::Run) -> Card {
        // The first line names the command; the others show when unfolded.
        let mut lines = run.command.trim().lines();
        let mut subject = lines.next().unwrap_or_default().to_string();
        let long = lines.next().is_some();
        if long {
            subject.push_str(" …");
        }
        let mut card = self.card(call, "$", &subject);
        if card.state == State::Failed
            && let Some(code) = run.exit_code
        {
            card.facts[0] = Span::styled(format!("exit {code}"), theme::ERROR);
        }
        let inner = self.inner();
        if self.expanded {
            let description = call
                .raw_input
                .as_ref()
                .and_then(|input| input.get("description")?.as_str());
            if let Some(description) = description {
                card.body.extend(self.dim(description));
            }
            if long || columns(&subject) + 16 > inner {
                let command = sub_render::plain(run.command.trim(), inner.saturating_sub(2).max(1));
                card.body
                    .extend(hang(command, Span::styled("$ ", theme::DIM), "  "));
            }
            if !run.output.trim().is_empty() {
                card.body
                    .extend(sub_render::ansi(run.output.trim_end(), inner));
            }
            return card;
        }
        let keep = match card.state {
            State::Failed => FAILED_ROWS,
            // Of what the user stopped, what was on the screen stays.
            State::Running | State::Open => RUNNING_ROWS,
            _ => {
                // Says that there is something to unfold.
                let lines = run.output.trim().lines().count();
                if lines > 0 {
                    let lines = count(lines, "line", "lines");
                    card.facts.insert(0, Span::styled(lines, theme::DIM));
                }
                return card;
            }
        };
        card.body = ending(&run.output, keep, inner);
        card
    }

    fn edit(self, call: &ToolCall, edits: &[Edited]) -> Card {
        let mut files: Vec<(&str, Vec<&Edited>)> = Vec::new();
        for edit in edits {
            match files.iter_mut().find(|(path, _)| *path == edit.path) {
                Some((_, parts)) => parts.push(edit),
                None => files.push((&edit.path, vec![edit])),
            }
        }
        let fragments = matches!(
            call.name.as_deref().map(|name| name.rsplit("__").next()),
            Some(Some("Edit" | "MultiEdit"))
        );
        let verb = |parts: &[&Edited]| match parts {
            [one] if one.old.as_ref().is_none_or(String::is_empty) && !one.new.is_empty() => {
                "Write"
            }
            [one] if one.old.is_none() => "Write",
            [one] if one.new.is_empty() && !fragments => "Delete",
            _ => "Edit",
        };
        let failed = state(call) == State::Failed;
        let mut card = match files.as_slice() {
            [] => self.card(call, &one_line(&call.title), ""),
            [(path, parts)] => {
                let mut card = self.card(call, verb(parts), &self.short(path));
                card.path = true;
                card
            }
            files => {
                let names: Vec<_> = files.iter().map(|(path, _)| self.short(path)).collect();
                let subject = format!("{} files: {}", files.len(), names.join(", "));
                self.card(call, "Edit", &subject)
            }
        };
        if !failed {
            let mut facts = counts(edits.iter());
            let same = edits
                .iter()
                .all(|edit| edit.old.as_ref().is_some_and(|old| *old == edit.new));
            if facts.is_empty() && !edits.is_empty() && same {
                facts.push(Span::styled("no change", theme::DIM));
            }
            card.facts.splice(0..0, facts);
        }
        // Why it failed matters more than what it would have changed.
        if failed || self.expanded {
            self.text(&call.output(), FAILED_ROWS, &mut card.body);
        }
        if !self.expanded {
            return card;
        }
        let inner = self.inner();
        for (path, parts) in &files {
            if files.len() > 1 {
                let counts = counts(parts.iter().copied());
                let room = inner.saturating_sub(24);
                let mut head = vec![
                    Span::styled(verb(parts), theme::BOLD),
                    Span::raw(format!(" {}  ", crate::view::tail(&self.short(path), room))),
                ];
                for (index, count) in counts.into_iter().enumerate() {
                    if index > 0 {
                        head.push(Span::styled(" · ", theme::DIM));
                    }
                    head.push(count);
                }
                card.body.push(Line::from(head));
            }
            for (index, part) in parts.iter().enumerate() {
                if index > 0 {
                    card.body.push(Line::styled("⋮", theme::DIM));
                }
                card.body.extend(sub_render::diff_from(
                    path,
                    part.old.as_deref(),
                    &part.new,
                    part.line,
                    inner,
                ));
            }
        }
        card
    }

    fn explore(self, calls: &[&ToolCall]) -> Card {
        let what = |call: &ToolCall| match call.activity() {
            Activity::Read { path } => ("Read", self.short(&path)),
            Activity::Search {
                what: Some(what),
                path,
            } => {
                let place = path.map(|path| self.short(&path));
                let place = place.filter(|path| path != ".");
                let place = place.map_or(String::new(), |path| format!(" in {path}"));
                ("Search", format!("\"{}\"{place}", one_line(&what)))
            }
            Activity::Search { path, .. } => (
                "List",
                path.map_or_else(|| call.title.clone(), |path| self.short(&path)),
            ),
            _ => ("", call.title.clone()),
        };
        let failed = calls
            .iter()
            .filter(|call| state(call) == State::Failed)
            .count();
        let mut card = if let [call] = calls {
            let (verb, subject) = what(call);
            let mut card = self.card(call, verb, &subject);
            card.path = verb != "Search";
            card
        } else {
            let running = calls.iter().find(|call| !call.finished());
            let mut files: Vec<String> = Vec::new();
            let mut searches = 0;
            for call in calls {
                match what(call) {
                    ("Read", path) if files.contains(&path) => {}
                    ("Read", path) => files.push(path),
                    _ => searches += 1,
                }
            }
            let mut counted = Vec::new();
            if !files.is_empty() {
                counted.push(count(files.len(), "file", "files"));
            }
            if searches > 0 {
                counted.push(count(searches, "search", "searches"));
            }
            let mut subject = counted.join(", ");
            if let Some(call) = running {
                let (verb, now) = what(call);
                subject.push_str(&format!(" · {verb} {now}"));
            }
            let mut facts: Vec<_> = failures(failed).into_iter().collect();
            facts.extend(stops(calls));
            facts.extend(self.took(calls));
            Card {
                state: match running {
                    Some(_) => State::Running,
                    None => ended(calls),
                },
                verb: if running.is_some() {
                    "Exploring"
                } else {
                    "Explored"
                }
                .to_string(),
                subject,
                path: false,
                facts,
                body: Vec::new(),
            }
        };
        let inner = self.width.saturating_sub(2).max(1);
        for call in calls {
            let failed = state(call) == State::Failed;
            if !self.expanded && !failed {
                continue;
            }
            let text = output(call);
            let mut lines = Vec::new();
            let room = if calls.len() > 1 {
                let (verb, subject) = what(call);
                let head = crate::view::cut(&format!("{verb} {subject}"), inner.saturating_sub(2));
                card.body.push(Line::from(vec![
                    mark(state(call)),
                    Span::raw(" "),
                    Span::raw(head),
                ]));
                inner.saturating_sub(2).max(1)
            } else {
                inner
            };
            if self.expanded {
                lines = sub_render::ansi(text.trim_end(), room);
            } else {
                head(&text, 1, room, false, &mut lines);
                lines = styled(lines, theme::ERROR);
            }
            if calls.len() > 1 && !lines.is_empty() {
                lines = hang(lines, Span::raw("  "), "  ");
            }
            if !text.trim().is_empty() {
                card.body.extend(lines);
            }
        }
        card
    }

    fn web(self, call: &ToolCall, web: &sub_core::Web) -> Card {
        let mut card = if web.search {
            self.card(
                call,
                "Search the web",
                &format!("\"{}\"", one_line(&web.what)),
            )
        } else {
            self.card(call, "Fetch", &web.what)
        };
        if self.expanded {
            card.body = sub_render::markdown(&web.output, self.inner());
        } else if card.state == State::Failed {
            self.text(&output(call), TEXT_ROWS, &mut card.body);
        } else if !web.sites.is_empty() {
            let sites = count(web.sites.len(), "site", "sites");
            card.facts.insert(0, Span::styled(sites, theme::DIM));
        }
        card
    }

    fn agent_facts(self, call: &ToolCall) -> Vec<Span<'static>> {
        let mut facts = Vec::new();
        facts.extend(ending_of(call));
        if !call.children.is_empty() {
            facts.push(Span::raw(count(call.children.len(), "tool", "tools")));
        }
        let failed = |child: &&ToolCall| state(child) == State::Failed;
        facts.extend(failures(call.children.iter().filter(failed).count()));
        facts.extend(self.took(&[call]));
        facts
    }

    /// What a subagent does now, or what came of it.
    fn agent_news(self, call: &ToolCall, result: Option<&str>, rows: usize) -> Vec<Line<'static>> {
        let mut lines = Vec::new();
        let inner = self.inner();
        if call.finished() {
            if let Some(result) = result {
                let shown: Vec<_> = sub_render::markdown(result, inner)
                    .into_iter()
                    .skip_while(|line| line.width() == 0)
                    .collect();
                if rows == 1 {
                    lines.extend(shown.into_iter().take(1));
                } else {
                    self.fold(shown, rows, &mut lines);
                }
            }
            return lines;
        }
        let child = call.children.iter().rev().find(|child| !child.finished());
        let said = call.said.last().map(|said| one_line(&said.text));
        let now = match child {
            Some(child) => {
                let card = self.call(child);
                Some(format!("{} {}", card.verb, one_line(&card.subject)))
            }
            None => said.filter(|text| !text.is_empty()),
        };
        if let Some(now) = now {
            let text = crate::view::cut(&format!("now: {now}"), inner);
            lines.push(Line::styled(text, theme::DIM));
        }
        lines
    }

    /// Everything a subagent was told, said and did, in order.
    fn agent_work(
        self,
        call: &ToolCall,
        prompt: Option<&str>,
        result: Option<&str>,
    ) -> Vec<Line<'static>> {
        let inner = self.inner();
        let mut lines = Vec::new();
        if let Some(prompt) = prompt {
            lines.extend(section("Prompt", prompt, inner));
        }
        let mut said = call.said.iter().peekable();
        for index in 0..=call.children.len() {
            while let Some(part) = said.next_if(|said| said.after <= index) {
                let text = sub_render::markdown(part.text.trim(), inner.saturating_sub(2).max(1));
                lines.extend(crate::blocks::agent(text));
            }
            if let Some(child) = call.children.get(index) {
                let scene = Scene {
                    layout: TuiLayout::Compact,
                    ..self.scene.clone()
                };
                let view = View {
                    width: inner,
                    expanded: true,
                    scene: &scene,
                };
                lines.extend(view.call(child).draw(view));
            }
        }
        if let Some(result) = result {
            lines.push(Line::styled("Result", theme::DIM));
            let text = sub_render::markdown(result, inner.saturating_sub(2).max(1));
            lines.extend(hang(text, Span::raw("  "), "  "));
        }
        lines
    }

    fn agents(self, calls: &[&ToolCall]) -> Card {
        let running = calls.iter().filter(|call| !call.finished()).count();
        let failed = calls
            .iter()
            .filter(|call| state(call) == State::Failed)
            .count();
        let mut facts = Vec::new();
        if running > 0 {
            facts.push(Span::raw(format!(
                "{}/{} done",
                calls.len() - running,
                calls.len()
            )));
        }
        facts.extend(failures(failed));
        facts.extend(stops(calls));
        facts.extend(self.took(calls));
        let inner = self.inner();
        let mut body = Vec::new();
        for call in calls {
            let Activity::Agent { prompt, result, .. } = call.activity() else {
                continue;
            };
            let row = Card {
                state: state(call),
                verb: one_line(&call.title),
                subject: String::new(),
                path: false,
                facts: self.agent_facts(call),
                body: Vec::new(),
            };
            body.push(row.line(inner));
            let within = View {
                width: self.width.saturating_sub(2),
                ..self
            };
            let lines = if self.expanded {
                within.agent_work(call, prompt.as_deref(), result.as_deref())
            } else {
                styled(within.agent_news(call, result.as_deref(), 1), theme::DIM)
            };
            if !lines.is_empty() {
                body.extend(hang(lines, Span::raw("  "), "  "));
            }
        }
        Card {
            state: match running {
                0 => ended(calls),
                _ => State::Running,
            },
            verb: count(calls.len(), "agent", "agents"),
            subject: String::new(),
            path: false,
            facts,
            body,
        }
    }

    /// Questions that got no answer at all.
    fn unanswered(self, asked: &Asked) -> Card {
        let verb = match asked.outcome {
            Outcome::Declined => "You skipped the question",
            _ => "You closed the question",
        };
        let rows = asked.answers.iter();
        Card {
            state: State::Open,
            verb: verb.to_string(),
            subject: String::new(),
            path: false,
            facts: Vec::new(),
            body: rows.flat_map(|row| self.dim(&row.question)).collect(),
        }
    }

    fn other(self, call: &ToolCall) -> Card {
        let title = one_line(&call.title);
        let title = if title.is_empty() {
            "Tool call".to_string()
        } else {
            tool_name(&title)
        };
        let mut card = self.card(call, &title, "");
        if self.quiet(&card) {
            if let Some(input) = call.raw_input.as_ref().filter(|input| !input.is_null()) {
                card.subject = self.input_rows(input, &title).join(" · ");
            }
            return card;
        }
        let inner = self.inner();
        if self.expanded {
            for (path, line) in &call.locations {
                let at = line.map_or(String::new(), |line| format!(":{line}"));
                card.body.extend(self.dim(&format!("{path}{at}")));
            }
        }
        if let Some(input) = &call.raw_input {
            let text = value_text(input);
            let empty = input.as_object().is_some_and(serde_json::Map::is_empty);
            if self.expanded {
                card.body.extend(section("Input", &text, inner));
            } else if !empty && !input.is_null() {
                let rows = self.input_rows(input, &title);
                let rows = rows.iter().take(INPUT_ROWS);
                card.body
                    .extend(rows.map(|row| Line::styled(crate::view::cut(row, inner), theme::DIM)));
            }
        }
        for content in &call.content {
            match content {
                ToolContent::Text(text) => self.text(text, TEXT_ROWS, &mut card.body),
                ToolContent::Other(text) => card.body.extend(self.dim(text)),
                ToolContent::Diff { .. } => {}
            }
        }
        // Some agents report only raw output; failures must never look empty.
        if (self.expanded || card.state == State::Failed) && call.content.is_empty() {
            self.text(&output(call), TEXT_ROWS, &mut card.body);
        }
        card
    }

    /// The input with one row for each part of it that the title does not
    /// say already, for a glance.
    fn input_rows(self, input: &serde_json::Value, title: &str) -> Vec<String> {
        use serde_json::Value;
        let one = |value: &Value| match value {
            Value::String(text) if !text.is_empty() => {
                let text: String = text.chars().take(PREVIEW_LINE_CHARS).collect();
                one_line(&text)
            }
            other => one_line(&other.to_string()),
        };
        let Value::Object(map) = input else {
            return vec![one(input)];
        };
        let said = |value: &Value| {
            value.as_str().is_some_and(|text| {
                let short = self.short(text);
                title.split(' ').any(|word| word == text || word == short)
            })
        };
        map.iter()
            .filter(|(_, value)| !said(value))
            .map(|(key, value)| format!("{}: {}", one_line(key), one(value)))
            .collect()
    }

    fn dim(self, text: &str) -> Vec<Line<'static>> {
        styled(sub_render::plain(text, self.inner()), theme::DIM)
    }

    fn text(self, text: &str, rows: usize, body: &mut Vec<Line<'static>>) {
        head(text, rows, self.inner(), self.expanded, body);
    }

    fn fold(self, mut lines: Vec<Line<'static>>, keep: usize, body: &mut Vec<Line<'static>>) {
        let hidden = lines.len().saturating_sub(keep);
        // A hint that hides a single line wastes the line it takes.
        if hidden > 1 && !self.expanded {
            lines.truncate(keep);
            lines.push(more(hidden, self.inner()));
        }
        body.extend(lines);
    }

    /// A path as seen from the project.
    fn short(self, path: &str) -> String {
        let path = one_line(path);
        let cwd = self.scene.cwd.trim_end_matches(['/', '\\']);
        match path.strip_prefix(cwd) {
            _ if cwd.is_empty() => path,
            Some("" | "/" | "\\") => ".".to_string(),
            Some(rest) => match rest.strip_prefix(['/', '\\']) {
                Some(rest) => rest.to_string(),
                // Only a folder whose name starts the same.
                None => path,
            },
            None => path,
        }
    }

    /// The time from the first start to the last end.
    fn took(self, calls: &[&ToolCall]) -> Option<Span<'static>> {
        let now = self.scene.now;
        let running = calls.iter().any(|call| !call.finished());
        let elapsed = if let [call] = calls {
            call.time.elapsed(now)?
        } else {
            let start = calls.iter().filter_map(|call| call.time.started).min()?;
            let ends = calls.iter().filter_map(|call| call.time.finished);
            let end = if running { now } else { ends.max()? };
            end.saturating_sub(start)
        };
        let shown = if running { 1000 } else { 100 };
        (elapsed >= shown).then(|| Span::styled(duration(elapsed, running), theme::DIM))
    }
}

impl Card {
    fn draw(self, view: View<'_>) -> Vec<Line<'static>> {
        let mut lines = vec![self.line(view.width)];
        if !view.railed() {
            if !self.body.is_empty() {
                lines.extend(hang(self.body, Span::raw("  "), "  "));
            }
            return lines;
        }
        let rail = match self.state {
            State::Running => theme::ACCENT,
            State::Failed => theme::ERROR,
            State::Mixed => theme::WARN,
            State::Done | State::Open => theme::RULE,
        };
        let inner = usize::from(view.inner());
        for line in self.body {
            let style = line.style;
            let gap = inner.saturating_sub(line.width());
            let mut spans = vec![Span::styled("│ ", rail)];
            spans.extend(line.spans.into_iter().map(|mut span| {
                span.style = style.patch(span.style);
                span
            }));
            // The background of a changed line reaches the edge.
            if style.bg.is_some() {
                spans.push(Span::styled(" ".repeat(gap), style));
            }
            lines.push(Line::from(spans));
        }
        lines
    }

    /// Mark, head and facts in one row.
    fn line(&self, width: u16) -> Line<'static> {
        let facts = self.facts(width / 2);
        let gap = if facts.is_empty() { 0 } else { 2 };
        let room = width.saturating_sub(2 + gap + span_columns(&facts));
        let mut spans = vec![mark(self.state), Span::raw(" ")];
        spans.extend(self.head(room));
        if gap > 0 {
            spans.push(Span::raw("  "));
            spans.extend(facts);
        }
        Line::from(spans)
    }

    fn head(&self, room: u16) -> Vec<Span<'static>> {
        let verb = crate::view::cut(&one_line(&self.verb), room);
        let left = room.saturating_sub(columns(&verb) + 1);
        let mut spans = vec![Span::styled(verb, theme::BOLD)];
        let subject = one_line(&self.subject);
        if !subject.is_empty() && left > 1 {
            let subject = if self.path {
                crate::view::tail(&subject, left)
            } else {
                crate::view::cut(&subject, left)
            };
            spans.push(Span::raw(format!(" {subject}")));
        }
        spans
    }

    /// As many facts as fit.
    fn facts(&self, room: u16) -> Vec<Span<'static>> {
        let mut spans: Vec<Span<'static>> = Vec::new();
        for fact in &self.facts {
            let used = span_columns(&spans);
            let gap = if spans.is_empty() { "" } else { " · " };
            if used + columns(gap) + columns(&fact.content) > room {
                break;
            }
            if !gap.is_empty() {
                spans.push(Span::styled(gap, theme::DIM));
            }
            spans.push(fact.clone());
        }
        spans
    }
}

fn state(call: &ToolCall) -> State {
    match call.status {
        acp::ToolCallStatus::Completed => State::Done,
        acp::ToolCallStatus::Failed if call.stopped() || call.rejected() => State::Open,
        acp::ToolCallStatus::Failed => State::Failed,
        _ => State::Running,
    }
}

/// How the calls of a group ended.
fn ended(calls: &[&ToolCall]) -> State {
    let count = |wanted| calls.iter().filter(|call| state(call) == wanted).count();
    match count(State::Failed) {
        0 if count(State::Open) > 0 => State::Open,
        0 => State::Done,
        failed if failed == calls.len() => State::Failed,
        _ => State::Mixed,
    }
}

fn mark(state: State) -> Span<'static> {
    match state {
        State::Running => Span::styled("●", theme::ACCENT),
        State::Mixed => Span::styled("!", theme::WARN),
        State::Done => Span::styled("✓", theme::OK),
        State::Failed => Span::styled("✗", theme::ERROR),
        State::Open => Span::styled("○", theme::DIM),
    }
}

/// What it returned; a failure that says so only in its raw output too.
fn output(call: &ToolCall) -> String {
    let text = call.output();
    match &call.raw_output {
        Some(raw) if text.trim().is_empty() && call.content.is_empty() => value_text(raw),
        _ => text,
    }
}

/// The end of what a command wrote; only the rows shown are laid out.
fn ending(text: &str, keep: usize, width: u16) -> Vec<Line<'static>> {
    let text = text.trim_end();
    if text.is_empty() {
        return Vec::new();
    }
    let total = text.lines().count();
    // A hint that hides a single line wastes the line it takes.
    let keep = if total == keep + 1 { total } else { keep };
    let shown: Vec<String> = text
        .lines()
        .skip(total.saturating_sub(keep))
        .map(|line| line.chars().take(PREVIEW_LINE_CHARS).collect())
        .collect();
    let mut rows = sub_render::ansi(&shown.join("\n"), width);
    let cut = rows.len().saturating_sub(keep);
    rows.drain(..cut);
    let hidden = total - shown.len();
    if hidden > 0 {
        rows.insert(0, unfold(format!("… {hidden} lines above"), width));
    } else if cut > 0 {
        rows.insert(0, unfold("…".to_string(), width));
    }
    rows
}

/// The beginning of a text.
fn head(text: &str, keep: usize, width: u16, all: bool, body: &mut Vec<Line<'static>>) {
    let text = text.trim_end();
    if text.is_empty() {
        return;
    }
    if all {
        body.extend(sub_render::ansi(text, width));
        return;
    }
    let total = text.lines().count();
    let keep = if total == keep + 1 { total } else { keep };
    let shown: Vec<String> = text
        .lines()
        .take(keep)
        .map(|line| line.chars().take(PREVIEW_LINE_CHARS).collect())
        .collect();
    let mut rows = sub_render::ansi(&shown.join("\n"), width);
    let cut = rows.len() > keep;
    rows.truncate(keep);
    body.extend(rows);
    if total > keep {
        body.push(more(total - keep, width));
    } else if cut {
        body.push(unfold("…".to_string(), width));
    }
}

fn counts<'a>(edits: impl Iterator<Item = &'a Edited>) -> Vec<Span<'static>> {
    let (added, removed) = edits.fold((0, 0), |(added, removed), edit| {
        let (a, r) = sub_render::change_count(edit.old.as_deref(), &edit.new);
        (added + a, removed + r)
    });
    let mut spans = Vec::new();
    if added > 0 {
        spans.push(Span::styled(format!("+{added}"), theme::OK));
    }
    if removed > 0 {
        spans.push(Span::styled(format!("−{removed}"), theme::ERROR));
    }
    spans
}

/// `mcp__server__tool` as people write it.
fn tool_name(title: &str) -> String {
    let parts = title
        .strip_prefix("mcp__")
        .and_then(|rest| rest.split_once("__"));
    match parts {
        Some((server, tool)) if !server.is_empty() && !tool.is_empty() => {
            format!("{server} · {tool}")
        }
        _ => title.to_string(),
    }
}

fn failures(failed: usize) -> Option<Span<'static>> {
    (failed > 0).then(|| Span::styled(format!("{failed} failed"), theme::ERROR))
}

/// The calls that the user refused or stopped.
fn stops(calls: &[&ToolCall]) -> Vec<Span<'static>> {
    let rejected = calls.iter().filter(|call| call.rejected()).count();
    let stopped = calls
        .iter()
        .filter(|call| call.stopped() && !call.rejected())
        .count();
    [(rejected, "rejected"), (stopped, "stopped")]
        .into_iter()
        .filter(|(count, _)| *count > 0)
        .map(|(count, what)| Span::styled(format!("{count} {what}"), theme::DIM))
        .collect()
}

/// What a call says of its end unless it went well.
fn ending_of(call: &ToolCall) -> Option<Span<'static>> {
    match state(call) {
        State::Failed => Some(Span::styled("failed", theme::ERROR)),
        State::Open if call.rejected() => Some(Span::styled("rejected", theme::DIM)),
        State::Open => Some(Span::styled("stopped", theme::DIM)),
        _ => None,
    }
}

fn count(count: usize, one: &str, many: &str) -> String {
    format!("{count} {}", if count == 1 { one } else { many })
}

fn duration(ms: u64, whole: bool) -> String {
    let seconds = ms / 1000;
    match seconds {
        0..10 if !whole => format!("{seconds}.{}s", ms % 1000 / 100),
        0..60 => format!("{seconds}s"),
        60..3600 => format!("{}m {:02}s", seconds / 60, seconds % 60),
        _ => format!("{}h {:02}m", seconds / 3600, seconds % 3600 / 60),
    }
}

fn span_columns(spans: &[Span<'_>]) -> u16 {
    spans.iter().map(|span| columns(&span.content)).sum()
}

/// How far a checklist is, with a bar if it fits in `width`.
pub fn progress(steps: &[Step], width: u16) -> Vec<Span<'static>> {
    const CELLS: usize = 10;
    let done = steps.iter().filter(|s| s.state == StepState::Done).count();
    let full = (done * CELLS).checked_div(steps.len()).unwrap_or(0);
    let count = format!("{done}/{} done", steps.len());
    let mut spans = vec![Span::styled(count, theme::DIM)];
    spans.extend(setbacks(steps));
    let words: usize = spans.iter().map(Span::width).sum();
    if words + CELLS < usize::from(width) {
        let bar = [
            Span::styled("━".repeat(full), theme::OK),
            Span::styled("─".repeat(CELLS - full), theme::RULE),
            Span::raw(" "),
        ];
        spans.splice(0..0, bar);
    }
    spans
}

/// The steps that did not get done and never will.
pub fn setbacks(steps: &[Step]) -> Vec<Span<'static>> {
    let count = |state| steps.iter().filter(|step| step.state == state).count();
    let mut spans = Vec::new();
    for (count, what, style) in [
        (count(StepState::Skipped), "skipped", theme::DIM),
        (count(StepState::Failed), "failed", theme::ERROR),
    ] {
        if count > 0 {
            spans.push(Span::styled(" · ", theme::DIM));
            spans.push(Span::styled(format!("{count} {what}"), style));
        }
    }
    if count(StepState::Stopped) > 0 {
        spans.push(Span::styled(" · stopped", theme::DIM));
    }
    spans
}

/// A question and what was answered, as the conversation and the review of
/// several questions show it.
pub fn answer(question: &str, answer: Option<&str>, width: u16) -> Vec<Line<'static>> {
    let room = width.saturating_sub(2).max(1);
    let mut lines = hang(
        sub_render::plain(question, room),
        Span::styled("? ", theme::WARN),
        "  ",
    );
    let (text, style) = match answer {
        Some(answer) => (answer, theme::ASK.patch(theme::BOLD)),
        None => ("(no answer)", theme::DIM),
    };
    lines.extend(hang(
        styled(sub_render::plain(text, room), style),
        Span::styled("> ", style),
        "  ",
    ));
    lines
}

#[cfg(test)]
mod tests {
    use super::*;

    fn row(call: &ToolCall, width: u16) -> String {
        let scene = Scene::default();
        let view = View {
            width,
            expanded: false,
            scene: &scene,
        };
        calls(&[call], None, view)[0].to_string()
    }

    #[test]
    fn a_long_question_does_not_hide_how_many_follow() {
        let mut call = ToolCall::new("q");
        call.name = Some("AskUserQuestion".into());
        let question = "Which database should the application use for its data?";
        call.raw_input = Some(serde_json::json!({"questions":
            [{"question": question}, {"question": "b"}, {"question": "c"}]}));
        assert!(row(&call, 40).contains("+2 more"), "{}", row(&call, 40));
    }

    #[test]
    fn a_stopped_checklist_says_so() {
        let step = |state| Step {
            text: "x".into(),
            state,
        };
        let steps = [StepState::Done, StepState::Stopped, StepState::Pending].map(step);
        let shown: String = progress(&steps, 60).iter().map(|s| &*s.content).collect();
        assert!(shown.ends_with("1/3 done · stopped"), "{shown}");
    }
}
