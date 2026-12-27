//! What rendered text looks like. The expected screens are written out, so a
//! change in them can be read in a review.

use pretty_assertions::assert_eq;
use ratatui::style::{Color, Modifier};
use sub_render::{
    Row, Theme, ansi_rows, change_count, copy_range, copy_text, diff_rows, diff_rows_from,
    markdown_rows, plain_rows,
};

fn screen(rows: &[Row]) -> String {
    let lines: Vec<String> = rows.iter().map(|r| r.line.to_string()).collect();
    lines.join("\n")
}

/// Compares with an indented block; `·` stands for a space at a line end.
#[track_caller]
fn check(rows: &[Row], want: &str) {
    let want: Vec<&str> = want
        .trim_matches('\n')
        .lines()
        .map(|l| l.strip_prefix("        ").unwrap_or(l))
        .collect();
    let got: Vec<String> = screen(rows).lines().map(|l| l.trim_end().into()).collect();
    assert_eq!(got.join("\n"), want.join("\n").trim_end());
}

fn md(source: &str, width: u16) -> Vec<Row> {
    markdown_rows(source, width, &Theme::dark())
}

#[test]
fn markdown_blocks() {
    let source = "# Title\nSome **bold**, *soft*, ~~old~~ `code`.\n\n\
        ## Next\n1. one\n   - deep\n     more\n2. two\n\n- [x] done\n- [ ] open\n\n\
        > quoted\n> > twice\n>\n> end\n\n---\n\n```rust\nfn main() {}\n\n```\nafter";
    check(
        &md(source, 20),
        "
        Title

        Some bold, soft, old
        code.

        Next

        1. one
           - deep
             more
        2. two

        - [x] done
        - [ ] open

        │ quoted
        │
        │ │ twice
        │
        │ end

        ────────────────────

          fn main() {}


        after",
    );
}

#[test]
fn loose_lists_and_code_in_lists() {
    check(
        &md(
            "9. a\n\n   b\n10. c\n    ```sh\n    ls\n    ```\n11. d\n",
            20,
        ),
        "
        9. a

           b

        10. c

              ls

        11. d",
    );
}

#[test]
fn chinese_and_emoji_wrap_by_width() {
    check(
        &md("- 你好，世界！这是一个测试。\n- 👩‍💻 emoji 和 e\u{301}", 12),
        "
        - 你好，世
          界！这是一
          个测试。
        - 👩‍💻 emoji
          和 e\u{301}",
    );
    check(
        &md("中文第一行\n中文第二行", 20),
        "
        中文第一行
        中文第二行",
    );
}

#[test]
fn links_show_their_address() {
    check(
        &md(
            "[here](http://a.b/c) <http://x.y> <me@x.y> [http://good](http://evil) ![pic](p.png)",
            200,
        ),
        "here (http://a.b/c) http://x.y me@x.y http://good (http://evil) [image: pic] (p.png)",
    );
    check(
        &md("see [docs]\n\n[docs]: http://a.b \"T\"\n", 80),
        "
        see docs (http://a.b)

        [docs]: http://a.b \"T\"",
    );
}

#[test]
fn single_tilde_and_html_stay_visible() {
    check(
        &md("~5~ <b>x</b><br>y <!-- hid -->", 80),
        "
        ~5~ <b>x</b>
        y <!-- hid -->",
    );
    check(
        &md("<div>\n<!-- a -->\n</div>\n\nx", 80),
        "
        <div>
        <!-- a -->
        </div>

        x",
    );
}

#[test]
fn table_fits_the_width() {
    let source = "|名称|Size|Note|\n|:-|-:|:-:|\n|苹果|10|a `b`|\n|x|2000|中文 and words|\n";
    check(
        &md(source, 60),
        "
        ┌──────┬──────┬────────────────┐
        │ 名称 │ Size │      Note      │
        ├──────┼──────┼────────────────┤
        │ 苹果 │   10 │      a b       │
        │ x    │ 2000 │ 中文 and words │
        └──────┴──────┴────────────────┘",
    );
    check(
        &md(source, 26),
        "
        ┌──────┬──────┬──────────┐
        │ 名称 │ Size │   Note   │
        ├──────┼──────┼──────────┤
        │ 苹果 │   10 │   a b    │
        ├──────┼──────┼──────────┤
        │ x    │ 2000 │ 中文 and │
        │      │      │  words   │
        └──────┴──────┴──────────┘",
    );
    check(
        &md(source, 14),
        "
        名称: 苹果
        Size: 10
        Note: a b
        ──────────────
        名称: x
        Size: 2000
        Note: 中文 and
        words",
    );
}

#[test]
fn styles_of_markdown() {
    let rows = md("a `b` **c**\n\n```rust\nlet x = \"s\"; // c\n```", 40);
    let style = |row: usize, text: &str| {
        let spans = &rows[row].line.spans;
        spans
            .iter()
            .find(|s| s.content.contains(text))
            .unwrap()
            .style
    };
    assert_eq!(style(0, "b").fg, Some(Color::Cyan));
    assert!(style(0, "c").add_modifier.contains(Modifier::BOLD));
    assert_eq!(style(2, "let").fg, Some(Color::Magenta));
    assert_eq!(style(2, "s").fg, Some(Color::Green));
    assert_eq!(style(2, "// c").fg, Some(Color::DarkGray));

    let rows = markdown_rows("a `b` [c](d)\n```rust\nlet x;\n```", 40, &Theme::no_color());
    assert!(screen(&rows).starts_with("a `b` c (d)"));
    for span in rows.iter().flat_map(|r| &r.line.spans) {
        assert_eq!((span.style.fg, span.style.bg), (None, None), "{span:?}");
    }
}

#[test]
fn diff_with_context_and_hunks() {
    let old: String = (1..=20).map(|i| format!("line {i}\n")).collect();
    let new = old
        .replace("line 2\n", "line two\n")
        .replace("line 18\n", "line 18\nadded 一二三四五六七\n");
    check(
        &diff_rows("a.txt", Some(&old), &new, 20, &Theme::dark()),
        "
         1   line 1
         2 - line 2
         2 + line two
         3   line 3
         4   line 4
         5   line 5
         ⋮
        16   line 16
        17   line 17
        18   line 18
        19 + added 一二三四
             五六七
        20   line 19
        21   line 20",
    );
}

#[test]
fn diff_styles() {
    let rows = diff_rows(
        "a.rs",
        Some("let a = 1;\n"),
        "let b = 1;\n",
        40,
        &Theme::dark(),
    );
    assert_eq!(rows[0].line.style.bg, Some(Color::Indexed(52)));
    assert_eq!(rows[1].line.style.bg, Some(Color::Indexed(22)));
    let marked: Vec<_> = rows[1]
        .line
        .spans
        .iter()
        .filter(|s| s.style.bg == Some(Color::Indexed(28)))
        .map(|s| s.content.as_ref())
        .collect();
    assert_eq!(marked, ["b"]);
    let keyword = rows[1].line.spans.iter().find(|s| s.content == "let");
    assert_eq!(keyword.unwrap().style.fg, Some(Color::Magenta));
}

#[test]
fn diff_shows_changes_that_cannot_be_seen() {
    for (old, new) in [("a\n", "a"), ("a\r\n", "a\n"), ("a\n", "a\u{202e}\n")] {
        let text = screen(&diff_rows("x", Some(old), new, 80, &Theme::dark()));
        assert!(text.contains("1 - a\n1 + a  (line end or inv"), "{text}");
    }
    assert!(diff_rows("x", Some("a\n"), "a\n", 80, &Theme::dark()).is_empty());
    check(
        &diff_rows("x", None, "a\n\tb\n", 80, &Theme::dark()),
        "
        1 + a
        2 +     b",
    );
    check(
        &diff_rows("x", Some("a\n"), "", 80, &Theme::dark()),
        "1 - a",
    );
}

#[test]
fn copy_has_no_wrap_breaks() {
    let long = "a paragraph   with several words and 一段没有空格的中文 at the end";
    let code = "    let value = compute(first, second,   third);\n\nnext();";
    for width in [1, 2, 3, 7, 10, 24, 200] {
        assert_eq!(copy_text(&plain_rows(long, width, &Theme::dark())), long);
        assert_eq!(copy_text(&ansi_rows(code, width, &Theme::dark())), code);
        assert_eq!(copy_text(&md(&format!("> {long}"), width)), long);
        let block = md(&format!("```rust\n{code}\n```"), width);
        assert_eq!(copy_text(&block), code, "{width}");
        let nested = md(&format!("> > ```\n> > {}\n> > ```", "x ".repeat(40)), width);
        assert_eq!(copy_text(&nested).trim_end(), "x ".repeat(40).trim_end());
        let diff = diff_rows("a.rs", None, code, width, &Theme::dark());
        assert_eq!(copy_text(&diff), code, "{width}");
    }
    let list = format!("- {long}\n- two");
    assert_eq!(copy_text(&md(&list, 12)), list);
}

#[test]
fn copy_part_of_the_screen() {
    let rows = plain_rows("中文 text\nsecond", 80, &Theme::dark());
    assert_eq!(copy_range(&rows, (0, 1), (0, 6)), "中文 t");
    assert_eq!(copy_range(&rows, (0, 5), (1, 3)), "text\nsec");
    assert_eq!(copy_range(&rows, (1, 2), (9, 9)), "cond");
    assert_eq!(copy_range(&rows, (5, 0), (2, 0)), "");
    assert_eq!(copy_range(&[], (0, 0), (0, 0)), "");
}

#[test]
fn plain_keeps_lines() {
    check(
        &plain_rows("a\r\n\n  b\tc\n", 80, &Theme::dark()),
        "
        a

          b c",
    );
    assert!(plain_rows("", 80, &Theme::dark()).is_empty());
}

/// Edit tools send fragments, whose last line has no line end.
#[test]
fn text_after_a_last_line_without_line_end_leaves_that_line_unchanged() {
    for (old, new) in [("a", "a\nb"), ("a", "a\nb\n"), ("a\n", "a\nb")] {
        let rows: Vec<String> = sub_render::diff("x", Some(old), new, 40)
            .iter()
            .map(|line| line.to_string().trim_end().to_string())
            .collect();
        assert_eq!(rows, ["1   a", "2 + b"], "{old:?} -> {new:?}");
    }
    // Where it is the only change, it shows.
    assert_eq!(sub_render::diff("x", Some("a"), "a\n", 80).len(), 2);
}

#[test]
fn a_part_of_a_file_keeps_its_line_numbers_and_changes_are_counted() {
    let rows = diff_rows_from("x", Some("a\nb"), "a\nc", Some(99), 80, &Theme::dark());
    let text = screen(&rows);
    assert!(
        text.contains("100 - b") && text.contains("100 + c"),
        "{text}"
    );
    let rows = diff_rows_from("x", Some("a\nb"), "a\nc", None, 80, &Theme::dark());
    check(&rows, "  a\n- b\n+ c");
    assert_eq!(change_count(Some("a\nb"), "a\nc\nd"), (2, 1));
    assert_eq!(change_count(None, "a\nb"), (2, 0));
    assert_eq!(change_count(Some("a\n"), "a"), (1, 1), "only the line end");
}
