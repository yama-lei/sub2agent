//! Shades, the mascot, small enough to stand beside the two header lines.

use ratatui::style::{Color, Style};
use ratatui::text::{Line, Span};

/// Two pixels make one cell. `W` fur, `P` inner ear, `K` frame, `T` lens.
const PIXELS: [&str; 4] = [
    ".W..W.", //
    ".P..P.", //
    "KTKKTK", //
    ".WWWW.",
];
pub const WIDTH: u16 = 6;

pub fn lines() -> Vec<Line<'static>> {
    PIXELS
        .chunks(2)
        .map(|rows| {
            let cells = rows[0].chars().zip(rows[1].chars());
            Line::from_iter(cells.map(|pair| match (color(pair.0), color(pair.1)) {
                (Some(top), Some(bottom)) => Span::styled("▀", Style::new().fg(top).bg(bottom)),
                (Some(top), None) => Span::styled("▀", Style::new().fg(top)),
                (None, Some(bottom)) => Span::styled("▄", Style::new().fg(bottom)),
                (None, None) => Span::raw(" "),
            }))
        })
        .collect()
}

fn color(pixel: char) -> Option<Color> {
    match pixel {
        'W' => Some(Color::Indexed(230)),
        'P' => Some(Color::Indexed(210)),
        'K' => Some(Color::Indexed(238)),
        'T' => Some(Color::Indexed(115)),
        _ => None,
    }
}
