//! The scrolling conversation.
//!
//! The position is an anchor (item, row inside it), not a distance from the
//! top, so only items near the screen are ever laid out: cost per frame does
//! not grow with the length of the conversation.

use std::collections::{HashMap, HashSet};
use std::ops::Range;

use ratatui::buffer::Buffer;
use ratatui::layout::Rect;
use ratatui::text::Line;
use sub_core::{Block, BlockId, BlockKind, ToolCall};
use sub_render::MarkdownStream;

use crate::cards::{self, Scene, View};
use crate::{blocks, theme};

/// Laid-out blocks kept around; far more than any screen shows.
const CACHE_LIMIT: usize = 512;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Position {
    /// Stick to the newest output.
    Follow,
    /// Keep a selected prompt at the top even on a short final page.
    Prompt(usize),
    /// `item` 0 is the header, `n` is block `n - 1`.
    At { item: usize, row: usize },
}

/// What the lines of an item were made from: the number of its blocks, the
/// sum of their revisions, and the second if its time is running.
type Stamp = (usize, u64, u64);

struct Entry {
    stamp: Stamp,
    width: u16,
    expanded: bool,
    lines: Vec<Line<'static>>,
    used: u64,
    stream: Option<(MarkdownStream, String)>,
}

pub struct Transcript {
    position: Position,
    /// Where the last frame started.
    top: (usize, usize),
    /// Rows to scroll at the next frame; negative is up.
    pending: isize,
    width: u16,
    height: u16,
    frame: u64,
    cache: HashMap<BlockId, Entry>,
    pub scene: Scene,
    /// The group looked at last, so that a long one is not searched for
    /// again for each of its blocks.
    group: Range<usize>,
    expand_all: bool,
    /// Blocks shown the other way round than `expand_all`.
    flipped: HashSet<BlockId>,
    /// What each visible screen row belongs to, for mouse clicks.
    rows: Vec<Option<BlockId>>,
    area: Rect,
    /// Newest content when the user scrolled away.
    seen: Option<(usize, u64)>,
    new_output: bool,
    /// Blocks that came since the user scrolled away.
    new_blocks: usize,
    /// The prompt shown in the first row while reading further down.
    sticky: Option<usize>,
    /// Text found by a search, shown wherever it is on the screen.
    pub mark: String,
    /// The last match: query, item and row.
    hit: Option<(String, usize, usize)>,
}

impl Default for Transcript {
    fn default() -> Self {
        Self {
            position: Position::Follow,
            top: (0, 0),
            pending: 0,
            width: 0,
            height: 0,
            frame: 0,
            cache: HashMap::new(),
            scene: Scene::default(),
            group: 0..0,
            expand_all: false,
            flipped: HashSet::new(),
            rows: Vec::new(),
            area: Rect::ZERO,
            seen: None,
            new_output: false,
            new_blocks: 0,
            sticky: None,
            mark: String::new(),
            hit: None,
        }
    }
}

impl Transcript {
    pub fn scroll(&mut self, rows: isize) {
        self.pending = self.pending.saturating_add(rows);
    }

    /// Half a screen, so that the eye keeps its place.
    pub fn page(&mut self, direction: isize) {
        let page = isize::try_from((self.height / 2).max(1)).unwrap_or(1);
        self.scroll(direction * page);
    }

    pub fn full_page(&mut self, direction: isize) {
        let page = isize::try_from(self.height.saturating_sub(2).max(1)).unwrap_or(1);
        self.scroll(direction * page);
    }

    /// Jump by user turns, independent of the number of tool calls and
    /// wrapped rows. Several keystrokes may arrive before the next draw.
    pub fn jump_prompt(&mut self, forward: bool, all: &[Block]) {
        let item = match self.position {
            Position::Follow => all.len() + 1,
            Position::At { item, row } => item + usize::from(row > 0 && !forward),
            Position::Prompt(item) => item,
        };
        let user = |block: &Block| matches!(block.kind, BlockKind::User(_));
        let target = if forward {
            all.iter().skip(item).position(user).map(|n| item + n)
        } else {
            all.iter().take(item.saturating_sub(1)).rposition(user)
        };
        if let Some(index) = target {
            self.position = Position::Prompt(index + 1);
            self.pending = 0;
            self.hit = None;
        }
    }

    /// Unfolds all blocks or folds them as before; returns the old state.
    pub fn expand(&mut self, all: bool) -> bool {
        let before = self.expand_all;
        self.expand_all = all;
        if !all && let Position::Prompt(item) = self.position {
            self.position = Position::At { item, row: 0 };
        }
        self.flipped.clear();
        self.hit = None;
        before
    }

    /// Moves to the next row that contains `query`, ignoring case; false if
    /// there is none in that direction.
    pub fn find(&mut self, query: &str, forward: bool, all: &[Block]) -> bool {
        self.group = 0..0;
        let query = query.to_lowercase();
        if query.is_empty() || self.width == 0 {
            return false;
        }
        let found = |t: &mut Self, item: usize| -> Vec<usize> {
            let Some(index) = item.checked_sub(1).filter(|index| *index < all.len()) else {
                return Vec::new();
            };
            if t.layout(index, all) == 0 {
                return Vec::new();
            }
            let block = &all[index];
            let lines = t.cache.get(&block.id).map_or(&[][..], |e| &e.lines);
            let rows = lines.iter().enumerate();
            rows.filter(|(_, line)| text_of(line).to_lowercase().contains(&query))
                .map(|(row, _)| row)
                .collect()
        };
        // Past the end it goes on from the other end.
        let mut hit = None;
        // n and N go on from the last match, not from one row above it.
        let start = match &self.hit {
            Some((last, item, row)) if *last == query => (*item, *row),
            _ => self.top,
        };
        for (top_item, top_row) in [start, if forward { (0, 0) } else { (all.len() + 1, 0) }] {
            if forward {
                for item in top_item.max(1)..=all.len() {
                    let rows = found(self, item);
                    hit = rows
                        .into_iter()
                        .find(|row| (item, *row) > (top_item, top_row))
                        .map(|row| (item, row));
                    if hit.is_some() {
                        break;
                    }
                }
            } else {
                for item in (1..=top_item.min(all.len())).rev() {
                    let rows = found(self, item);
                    hit = rows
                        .into_iter()
                        .rev()
                        .find(|row| (item, *row) < (top_item, top_row))
                        .map(|row| (item, row));
                    if hit.is_some() {
                        break;
                    }
                }
            }
            if hit.is_some() {
                break;
            }
        }
        let Some((item, row)) = hit else {
            return false;
        };
        self.position = Position::At { item, row };
        self.hit = Some((query, item, row));
        // The first row may show the prompt above.
        self.pending = -1;
        true
    }

    pub fn show_top(&mut self) {
        self.pending = 0;
        self.position = Position::At { item: 0, row: 0 };
    }

    pub fn follow(&mut self) {
        self.pending = 0;
        self.position = Position::Follow;
    }

    pub fn covers(&self, column: u16, row: u16) -> bool {
        self.area.contains((column, row).into())
    }

    /// Handles a click; true if it did something.
    pub fn click(&mut self, column: u16, row: u16, blocks: &[Block]) -> bool {
        if !self.covers(column, row) {
            return false;
        }
        if self.position != Position::Follow && row + 1 == self.area.bottom() {
            self.follow();
            return true;
        }
        if let Some(item) = self.sticky.filter(|_| row == self.area.y) {
            self.pending = 0;
            self.position = Position::At { item, row: 0 };
            return true;
        }
        let Some(Some(id)) = self.rows.get(usize::from(row - self.area.y)).copied() else {
            return false;
        };
        let foldable = blocks
            .iter()
            .rev()
            .find(|block| block.id == id)
            .is_some_and(|block| blocks::foldable(&block.kind));
        if foldable && !self.flipped.remove(&id) {
            self.flipped.insert(id);
        }
        foldable
    }

    pub fn draw(&mut self, area: Rect, buf: &mut Buffer, header: &[Line<'static>], all: &[Block]) {
        self.frame += 1;
        self.area = area;
        self.group = 0..0;
        self.rows.clear();
        if area.is_empty() {
            return;
        }
        if area.width != self.width {
            self.keep_place(area.width, header, all);
        }
        self.width = area.width;
        self.height = area.height;
        self.apply_scroll(header, all);

        let screen = usize::from(area.height);
        let newest = (all.len(), all.last().map_or(0, |block| block.rev));
        let position = self.position;
        let anchor = match position {
            Position::Prompt(item) if item <= all.len() => Some((item, 0)),
            Position::At { item, row } if self.below(item, row, screen, header, all) => {
                Some((item, row))
            }
            _ => None,
        };
        let start = if let Some(anchor) = anchor {
            let seen = *self.seen.get_or_insert(newest);
            self.new_output = seen != newest;
            self.new_blocks = newest.0.saturating_sub(seen.0);
            anchor
        } else {
            self.position = Position::Follow;
            self.seen = None;
            self.new_output = false;
            self.last_page(screen, header, all)
        };
        self.top = start;
        self.paint(start, area, buf, header, all);
        self.sticky = None;
        if self.position != Position::Follow {
            self.paint_sticky(start, area, buf, all);
            self.paint_hint(area, buf);
        }
        if self.cache.len() > CACHE_LIMIT {
            let frame = self.frame;
            self.cache.retain(|_, entry| entry.used == frame);
        }
    }

    fn paint(
        &mut self,
        start: (usize, usize),
        area: Rect,
        buf: &mut Buffer,
        header: &[Line<'static>],
        all: &[Block],
    ) {
        let (mut item, mut skip) = start;
        let mut y = area.y;
        while y < area.bottom() && item <= all.len() {
            let height = self.height_of(item, header, all);
            let block = item.checked_sub(1).and_then(|index| all.get(index));
            let lines = match block {
                None => header,
                Some(block) => self
                    .cache
                    .get(&block.id)
                    .map_or(&[][..], |entry| &entry.lines),
            };
            for row in skip..height {
                if y >= area.bottom() {
                    break;
                }
                if let Some(line) = lines.get(row) {
                    buf.set_line(area.x, y, line, area.width);
                    if !self.mark.is_empty() {
                        mark(buf, area, y, &text_of(line), &self.mark);
                    }
                }
                self.rows
                    .push(block.filter(|_| row < lines.len()).map(|block| block.id));
                y += 1;
            }
            skip = 0;
            item += 1;
        }
    }

    /// The prompt that the rows on the screen answer, if it is above them.
    fn paint_sticky(
        &mut self,
        (item, row): (usize, usize),
        area: Rect,
        buf: &mut Buffer,
        all: &[Block],
    ) {
        if area.height < 4
            || (row == 0
                && item > 0
                && matches!(all.get(item - 1).map(|b| &b.kind), Some(BlockKind::User(_))))
        {
            return;
        }
        let before = item.saturating_sub(usize::from(row == 0));
        let Some((index, text)) = all[..before.min(all.len())]
            .iter()
            .enumerate()
            .rev()
            .find_map(|(index, block)| match &block.kind {
                BlockKind::User(text) => Some((index, text)),
                _ => None,
            })
        else {
            return;
        };
        self.sticky = Some(index + 1);
        let line = crate::view::cut(
            &crate::choices::one_line(text),
            area.width.saturating_sub(2),
        );
        clear_row(buf, area, area.y);
        buf.set_stringn(area.x, area.y, "❯ ", 2, theme::ACCENT);
        buf.set_stringn(
            area.x + 2,
            area.y,
            line,
            usize::from(area.width),
            theme::DIM,
        );
    }

    fn paint_hint(&self, area: Rect, buf: &mut Buffer) {
        let count;
        let (text, style) = match self.new_blocks {
            0 if self.new_output => (" ↓ New output (ctrl+end) ", theme::SELECTED),
            0 => (" ↓ Jump to the end (ctrl+end) ", theme::DIM),
            new => {
                let plural = if new == 1 { "" } else { "s" };
                count = format!(" ↓ {new} new message{plural} (ctrl+end) ");
                (count.as_str(), theme::SELECTED)
            }
        };
        let y = area.bottom() - 1;
        clear_row(buf, area, y);
        let width = u16::try_from(text.chars().count()).unwrap_or(0);
        let x = area.x + area.width.saturating_sub(width) / 2;
        buf.set_stringn(x, y, text, usize::from(area.width), style);
    }

    /// Rows of an item including the blank line after it. Calls of one row
    /// form a list with the calls that follow.
    fn height_of(&mut self, item: usize, header: &[Line<'static>], all: &[Block]) -> usize {
        match item.checked_sub(1) {
            None => header.len() + 1,
            Some(index) if index < all.len() => match self.layout(index, all) {
                0 => 0,
                1 if matches!(all[index].kind, BlockKind::Tool(_)) => {
                    let next = all.get(self.group(index, all).end);
                    let listed = next.is_some_and(|b| matches!(b.kind, BlockKind::Tool(_)));
                    1 + usize::from(!listed)
                }
                rows => rows + 1,
            },
            Some(_) => 0,
        }
    }

    /// The neighbouring blocks that are shown as one with block `index`.
    fn group(&mut self, index: usize, all: &[Block]) -> Range<usize> {
        if self.group.contains(&index) {
            return self.group.clone();
        }
        let Some(group) = all[index].group() else {
            return index..index + 1;
        };
        let same = |block: &&Block| block.group() == Some(group);
        let before = all[..index].iter().rev().take_while(same).count();
        let after = all[index..].iter().take_while(same).count();
        self.group = index - before..index + after;
        self.group.clone()
    }

    pub fn shows(&self, id: BlockId) -> bool {
        self.rows.contains(&Some(id))
    }

    /// Lays out block `index`; its rows. The first block of a group stands
    /// for all of it, the others have no rows.
    fn layout(&mut self, index: usize, all: &[Block]) -> usize {
        let group = self.group(index, all);
        if group.start != index {
            return 0;
        }
        let block = &all[index];
        let calls: Vec<&ToolCall> = all[group.clone()]
            .iter()
            .filter_map(|block| match &block.kind {
                BlockKind::Tool(call) => Some(&**call),
                _ => None,
            })
            .collect();
        let running = calls.iter().any(|call| !call.finished());
        let revs = all[group].iter().map(|block| block.rev).sum();
        let second = if running { self.scene.now / 1000 } else { 0 };
        let stamp = (calls.len(), revs, second);
        let expanded = self.expand_all != self.flipped.contains(&block.id);
        let (width, frame) = (self.width, self.frame);
        let mut stream = None;
        if let Some(entry) = self.cache.get_mut(&block.id) {
            if entry.stamp == stamp && entry.width == width && entry.expanded == expanded {
                entry.used = frame;
                return entry.lines.len();
            }
            stream = entry.stream.take();
        }
        let (lines, stream) = match &block.kind {
            // Only the growing tail of streamed Markdown is parsed again.
            BlockKind::Agent { text, open: true } => {
                let (mut markdown, mut pushed) = stream.unwrap_or_default();
                if !text.starts_with(&pushed) {
                    (markdown, pushed) = Default::default();
                }
                let chunk = &text[pushed.len()..];
                markdown.push(chunk);
                pushed.push_str(chunk);
                let lines = blocks::agent(markdown.lines(width.saturating_sub(2).max(1)));
                (lines, Some((markdown, pushed)))
            }
            kind => {
                let view = View {
                    width,
                    expanded,
                    scene: &self.scene,
                };
                let lines = match block.group() {
                    Some(group) => cards::calls(&calls, Some(group), view),
                    None => blocks::render(kind, view),
                };
                (lines, None)
            }
        };
        let height = lines.len();
        self.cache.insert(
            block.id,
            Entry {
                stamp,
                width,
                expanded,
                lines,
                used: frame,
                stream,
            },
        );
        height
    }

    /// Whether more than `screen` rows follow the given position.
    fn below(
        &mut self,
        item: usize,
        row: usize,
        screen: usize,
        header: &[Line<'static>],
        all: &[Block],
    ) -> bool {
        let mut rows = 0;
        for next in item..=all.len() {
            rows += self.height_of(next, header, all);
            if rows > screen + row {
                return true;
            }
        }
        false
    }

    /// The position that shows the end of the conversation.
    fn last_page(
        &mut self,
        screen: usize,
        header: &[Line<'static>],
        all: &[Block],
    ) -> (usize, usize) {
        let mut rows = 0;
        for item in (0..=all.len()).rev() {
            rows += self.height_of(item, header, all);
            if rows >= screen {
                return (item, rows - screen);
            }
        }
        (0, 0)
    }

    fn apply_scroll(&mut self, header: &[Line<'static>], all: &[Block]) {
        let pending = std::mem::take(&mut self.pending);
        if pending == 0 {
            return;
        }
        let (mut item, mut row) = match self.position {
            Position::Follow if pending > 0 => return,
            // New output may have arrived since the last frame.
            Position::Follow => self.last_page(usize::from(self.height), header, all),
            Position::At { item, row } => (item.min(all.len()), row),
            Position::Prompt(item) => (item.min(all.len()), 0),
        };
        let mut left = pending.unsigned_abs();
        if pending < 0 {
            while left > row {
                if item == 0 {
                    left = row;
                    break;
                }
                left -= row;
                item -= 1;
                row = self.height_of(item, header, all);
            }
            row -= left;
        } else {
            row += left;
            loop {
                let height = self.height_of(item, header, all);
                if row < height || item >= all.len() {
                    break;
                }
                row -= height;
                item += 1;
            }
        }
        self.position = Position::At { item, row };
    }

    /// After a width change the same text stays at the top of the screen.
    fn keep_place(&mut self, width: u16, header: &[Line<'static>], all: &[Block]) {
        let Position::At { item, row } = self.position else {
            self.width = width;
            return;
        };
        let before = self.height_of(item, header, all).max(1);
        self.width = width;
        let after = self.height_of(item, header, all);
        self.position = Position::At {
            item,
            row: (row * after / before).min(after.saturating_sub(1)),
        };
    }
}

fn clear_row(buf: &mut Buffer, area: Rect, y: u16) {
    let row = Rect {
        y,
        height: 1,
        ..area
    };
    buf.set_style(row, ratatui::style::Style::reset());
    for x in area.x..area.right() {
        buf[(x, y)].set_symbol(" ");
    }
}

pub fn text_of(line: &Line<'_>) -> String {
    line.spans
        .iter()
        .map(|span| span.content.as_ref())
        .collect()
}

/// Shows where `query` is in a drawn row.
fn mark(buf: &mut Buffer, area: Rect, y: u16, text: &str, query: &str) {
    // ASCII case folding keeps byte positions where they are.
    let (text_folded, query) = (text.to_ascii_lowercase(), query.to_ascii_lowercase());
    for (at, _) in text_folded.match_indices(&query) {
        let x = area.x + crate::editor::columns(&text[..at]);
        let width = crate::editor::columns(&text[at..at + query.len()]);
        let found = Rect::new(x, y, width, 1).intersection(area);
        buf.set_style(found, theme::FOUND);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::Instant;

    fn block(id: u64, text: &str) -> Block {
        Block {
            id: BlockId(id),
            rev: 1,
            kind: BlockKind::User(text.to_string()),
        }
    }

    fn many(count: u64) -> Vec<Block> {
        (0..count)
            .map(|id| block(id, &format!("message {id}")))
            .collect()
    }

    fn screen(t: &mut Transcript, width: u16, height: u16, all: &[Block]) -> Vec<String> {
        let area = Rect::new(0, 0, width, height);
        let mut buf = Buffer::empty(area);
        t.draw(area, &mut buf, &[Line::from("header")], all);
        (0..height)
            .map(|y| {
                (0..width)
                    .map(|x| buf[(x, y)].symbol())
                    .collect::<String>()
                    .trim_end()
                    .to_string()
            })
            .collect()
    }

    #[test]
    fn follows_the_end_until_scrolled_up() {
        let mut all = many(20);
        let mut t = Transcript::default();
        assert_eq!(screen(&mut t, 40, 4, &all)[2], "❯ message 19");
        t.scroll(-2);
        assert_eq!(screen(&mut t, 40, 4, &all)[2], "❯ message 18");
        all.push(block(20, "message 20"));
        let rows = screen(&mut t, 40, 4, &all);
        assert_eq!(rows[2], "❯ message 18", "reading position moved");
        assert!(rows[3].contains("1 new message "), "{rows:?}");
        t.scroll(100);
        assert_eq!(screen(&mut t, 40, 4, &all)[2], "❯ message 20");
    }

    #[test]
    fn scrolling_past_the_top_stops_at_the_header() {
        let all = many(20);
        let mut t = Transcript::default();
        screen(&mut t, 40, 6, &all);
        t.scroll(-1000);
        assert_eq!(screen(&mut t, 40, 6, &all)[0], "header");
        t.scroll(2);
        assert_eq!(screen(&mut t, 40, 6, &all)[0], "❯ message 0");
    }

    #[test]
    fn a_short_conversation_starts_at_the_top_and_cannot_scroll() {
        let all = many(2);
        let mut t = Transcript::default();
        t.scroll(-5);
        let rows = screen(&mut t, 40, 10, &all);
        assert_eq!(
            (rows[0].as_str(), rows[2].as_str()),
            ("header", "❯ message 0")
        );
        assert!(!rows[9].contains("Jump"));
    }

    #[test]
    fn scrolling_lays_out_only_what_is_near_the_screen() {
        let all = many(10_000);
        let mut t = Transcript::default();
        let started = Instant::now();
        for _ in 0..100 {
            screen(&mut t, 80, 40, &all);
            t.page(-1);
        }
        assert!(t.cache.len() <= CACHE_LIMIT + 40, "{}", t.cache.len());
        assert!(started.elapsed().as_secs() < 5);
    }

    #[test]
    fn the_prompt_of_what_is_read_stays_on_top() {
        let mut all = many(3);
        all.push(Block {
            id: BlockId(9),
            rev: 1,
            kind: BlockKind::Agent {
                text: (0..30).map(|n| format!("line {n}\n\n")).collect(),
                open: false,
            },
        });
        let mut t = Transcript::default();
        screen(&mut t, 40, 10, &all);
        t.scroll(-10);
        let rows = screen(&mut t, 40, 10, &all);
        assert_eq!(rows[0], "❯ message 2");
        assert!(t.find("message 1", false, &all));
        assert_eq!(screen(&mut t, 40, 10, &all)[1], "❯ message 1");
        assert!(!t.find("nowhere", true, &all));
        assert!(t.find("message 1", true, &all), "from the top again");
    }

    /// Several looks in a row are one card, until something else comes.
    #[test]
    fn neighbouring_looks_are_one_card() {
        let look = |id: u64| {
            let call = ToolCall {
                id: format!("c{id}"),
                name: None,
                title: "Read a.rs".into(),
                kind: acp_client::schema::ToolKind::Read,
                status: acp_client::schema::ToolCallStatus::Completed,
                content: Vec::new(),
                locations: Vec::new(),
                raw_input: None,
                raw_output: None,
                subagent: false,
                children: Vec::new(),
                said: Vec::new(),
                time: Default::default(),
                exit_code: None,
                stopped: false,
                asked: None,
            };
            Block {
                id: BlockId(id),
                rev: 1,
                kind: BlockKind::Tool(Box::new(call)),
            }
        };
        let all = [look(0), look(1), block(2, "stop"), look(3)];
        let mut t = Transcript::default();
        assert_eq!(t.group(1, &all), 0..2);
        assert_eq!(t.group(2, &all), 2..3);
        assert_eq!(t.group(3, &all), 3..4);
    }
}
