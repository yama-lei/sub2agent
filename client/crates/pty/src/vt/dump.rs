//! The whole state as text, as `dump` in internal/testsupport/peer/compare_test.go
//! writes it.

use std::fmt::Write;

use super::Model;

impl Model {
    pub(crate) fn dump(&self) -> String {
        let mut out = String::new();
        let (m, c) = (&self.modes, &self.charsets);
        let _ = writeln!(
            out,
            "cursor {},{} wrap {} certain {} pen {}",
            self.cy,
            self.cx,
            self.wrap_next,
            self.certain,
            hex(&self.pen.sgr()),
        );
        let _ = writeln!(
            out,
            "modes {} {} {} {} {} region {}-{} charsets {} {} {} {}",
            m.cursor_visible,
            m.autowrap,
            m.origin,
            m.insert,
            m.side_margins,
            self.top,
            self.bottom,
            c.g0,
            c.g1,
            u8::from(c.shifted),
            self.single_shift,
        );
        for s in [&self.saved, &self.saved_1049].into_iter().flatten() {
            let pen = s.pen.sgr();
            let _ = writeln!(
                out,
                "saved {},{} {} {} {}",
                s.cy,
                s.cx,
                s.wrap_next,
                s.certain,
                hex(&pen)
            );
        }
        if let Some((glyph, width)) = self.last {
            let _ = writeln!(out, "last {} {width}", hex(glyph.as_str()));
        }
        out.push_str("tabs");
        for (i, _) in self.tabs.iter().enumerate().filter(|(_, on)| **on) {
            let _ = write!(out, " {i}");
        }
        let _ = write!(out, "\nalt {}", self.alt);
        for row in self.grid.iter().chain(&self.other) {
            out.push('\n');
            let mut pen = String::new();
            for cell in row {
                let sgr = cell.pen.sgr();
                if sgr != pen {
                    let _ = write!(out, "<{}>", &sgr[1..]);
                    pen = sgr;
                }
                if !cell.known {
                    out.push('?');
                }
                let _ = write!(out, "{}|", cell.glyph.as_str());
                if cell.width != 1 {
                    let _ = write!(out, "{}", cell.width);
                }
            }
        }
        out
    }
}

pub(crate) fn hex(text: &str) -> String {
    text.bytes().map(|b| format!("{b:02x}")).collect()
}
