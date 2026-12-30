//! The agents' own logos, small enough to stand beside the header.
//!
//! Claude's is the figure its CLI opens with, OMP's follows the one of its
//! welcome screen, and the others are redrawn from the vendors' icons (see
//! THIRD_PARTY_NOTICES). Only the foreground is coloured, so the shapes
//! survive `NO_COLOR` and any background.

use ratatui::style::{Color, Style};
use ratatui::text::{Line, Span};

/// Rows of cells, each with its colours: one letter per cell, see [`color`].
pub type Logo = &'static [(&'static str, &'static str)];

const CLAUDE: Logo = &[
    (" ▐▛███▜▌ ", "ccccccccc"),
    ("▝▜█████▛▘", "ccccccccc"),
    ("  ▘▘ ▝▝  ", "ccccccccc"),
];
const CODEX: Logo = &[
    (" ▗▄██▄▖ ", "llllllll"),
    ("▐█ >_ █▌", "mmmmmmmm"),
    (" ▝▀██▀▘ ", "iiiiiiii"),
];
const ANTIGRAVITY: Logo = &[
    ("   ▟█▙   ", "   yor   "),
    ("  ▟█▀█▙  ", "  ggorr  "),
    ("▗▟▛   ▜▙▖", "bbb   bbb"),
];
const OMP: Logo = &[
    ("████████", "ppvvuuaa"),
    (" ██  ██ ", "ppvvuuaa"),
    (" ▀▀  ██ ", "ppvvuuaa"),
];
const PI: Logo = &[("█▀█ ", "    "), ("█▀ █", "    ")];
const GEMINI: Logo = &[
    ("   ▟▙   ", "   rr   "),
    ("▗▄████▄▖", "yybbbbbb"),
    ("  ▝██▘  ", "  gggg  "),
];
const OPENCODE: Logo = &[("█▀▀▀█", "     "), ("█   █", "     "), ("█▄▄▄█", "     ")];

/// An agent we know, by its id or by the program that runs it.
#[derive(Clone, Copy)]
pub struct Known {
    /// Its key in Herdr's table of programs, which gives it an icon there.
    pub herdr: &'static str,
    pub logo: Logo,
}

pub fn of(name: &str) -> Option<Known> {
    let (herdr, logo) = match name {
        "claude" | "claude-code" | "claude-code-acp" | "claude-agent-acp" => ("claude", CLAUDE),
        "codex" | "codex-acp" => ("codex", CODEX),
        "agy" | "antigravity" => ("antigravity", ANTIGRAVITY),
        "omp" | "oh-my-pi" => ("omp", OMP),
        "pi" | "pi-acp" => ("pi", PI),
        "gemini" => ("gemini", GEMINI),
        "opencode" => ("opencode", OPENCODE),
        _ => return None,
    };
    Some(Known { herdr, logo })
}

pub fn width(logo: Logo) -> u16 {
    logo.first()
        .map_or(0, |(cells, _)| crate::editor::columns(cells))
}

pub fn lines(logo: Logo) -> impl Iterator<Item = Line<'static>> {
    logo.iter().map(|(cells, colors)| {
        let cells = cells.chars().zip(colors.chars());
        Line::from_iter(cells.map(|(cell, key)| Span::styled(cell.to_string(), color(key))))
    })
}

fn color(key: char) -> Style {
    let index = match key {
        'c' => 173, // Claude's clay
        'l' => 147, // Codex, from light to deep
        'm' => 105,
        'i' => 63,
        'g' => 71, // Google's four, and the orange between two of them
        'y' => 214,
        'o' => 208,
        'r' => 203,
        'b' => 69,
        'p' => 206, // OMP, from pink to aqua
        'v' => 135,
        'u' => 74,
        'a' => 44,
        // Black on white and white on black: the terminal's own colour.
        _ => return Style::new(),
    };
    Style::new().fg(Color::Indexed(index))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn every_logo_is_a_block_of_at_most_three_rows_with_a_colour_per_cell() {
        for name in ["claude", "codex", "agy", "omp", "pi", "gemini", "opencode"] {
            let logo = of(name).expect(name).logo;
            assert!((2..=3).contains(&logo.len()), "{name}");
            for (cells, colors) in logo {
                assert_eq!(crate::editor::columns(cells), width(logo), "{name}");
                assert_eq!(cells.chars().count(), colors.chars().count(), "{name}");
                // Only the two black-and-white logos leave cells uncoloured.
                let bare = |(cell, key)| cell != ' ' && color(key) == Style::new();
                assert!(
                    matches!(name, "pi" | "opencode")
                        || !cells.chars().zip(colors.chars()).any(bare),
                    "{name}: {cells}"
                );
            }
        }
        assert!(of("demo").is_none());
    }
}
