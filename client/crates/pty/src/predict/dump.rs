//! The whole state as text, as `dump` in internal/testsupport/peer/compare_test.go
//! writes it.

use std::fmt::Write;

use super::Predictor;
use crate::vt::dump::hex;

impl Predictor {
    pub(crate) fn dump(&self) -> String {
        let (mean, at) = (self.round_trip.unwrap_or_default(), self.blocked_at);
        let mut out = format!(
            "epoch {} {} {} srtt {} {} {} moved {} blocked {}",
            self.epoch.confirmed,
            self.epoch.disabled,
            self.epoch.misses,
            mean.as_nanos(),
            self.display,
            self.underline,
            self.moved,
            at.is_some(),
        );
        if let Some((row, col)) = at {
            let _ = write!(out, " {row},{col}");
        }
        for p in &self.pending {
            let glyph = hex(&p.glyph.to_string());
            let _ = write!(
                out,
                "\npredicted {},{}+{} {glyph} {}",
                p.row, p.col, p.width, p.erase
            );
        }
        for s in &self.shown {
            let glyph = hex(&s.glyph.to_string());
            let _ = write!(out, "\nshown {},{} {glyph} {}", s.row, s.col, s.underline);
        }
        out + "\n" + &self.model.dump()
    }
}
