package client

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/bayma888/sub2agent/internal/config"
)

// term replays everything the predictor writes into a second screen model:
// what the user's terminal actually shows.
type predHarness struct {
	t    *testing.T
	p    *predictor
	term *vtScreen
	now  time.Time
}

func newPredHarness(t *testing.T, mode string) *predHarness {
	h := &predHarness{t: t, p: newPredictor(mode, 20, 5), term: newVTScreen(20, 5), now: time.Unix(1000, 0)}
	h.p.now = func() time.Time { return h.now }
	h.server("\x1b[2J\x1b[3;3H")
	return h
}

func (h *predHarness) server(s string) { h.term.feed(h.p.server([]byte(s))) }
func (h *predHarness) key(s string)    { h.term.feed(h.p.key([]byte(s))) }
func (h *predHarness) tick()           { h.term.feed(h.p.tick()) }

// screensEqual: the terminal shows exactly the server's screen.
func (h *predHarness) screensEqual() {
	h.t.Helper()
	for r := 0; r < 5; r++ {
		if a, b := rowText(h.term, r), rowText(h.p.scr, r); a != b {
			h.t.Fatalf("row %d: terminal %q server %q", r, a, b)
		}
	}
	if h.term.cy != h.p.scr.cy || h.term.cx != h.p.scr.cx {
		h.t.Fatalf("cursor: terminal %d,%d server %d,%d", h.term.cy, h.term.cx, h.p.scr.cy, h.p.scr.cx)
	}
	if h.term.pen != h.p.scr.pen {
		h.t.Fatalf("pen: terminal %q server %q", h.term.pen.sgr(), h.p.scr.pen.sgr())
	}
}

// echo is what a CUP-driven line editor sends for a glyph at (row, col).
func echo(glyph string, row, col int) string {
	var b bytes.Buffer
	b.WriteString("\x1b[?25l")
	b.WriteString(cupStr(row, col))
	b.WriteString(glyph)
	b.WriteString("\x1b[?25h")
	return b.String()
}

func cupStr(row, col int) string {
	var b strings.Builder
	cup(&b, row, col)
	return b.String()
}

func TestPredictFirstEpochIsTentative(t *testing.T) {
	h := newPredHarness(t, config.PredictAlways)
	h.key("a")
	if rowText(h.term, 2)[2] != ' ' {
		t.Fatal("a tentative prediction was drawn")
	}
	h.now = h.now.Add(200 * time.Millisecond)
	h.server(echo("a", 2, 2) + cupStr(2, 3))
	if !h.p.epochConfirmed || len(h.p.preds) != 0 {
		t.Fatalf("confirmed=%v pending=%d", h.p.epochConfirmed, len(h.p.preds))
	}
	h.key("bc")
	if got := rowText(h.term, 2)[:5]; got != "  abc" || h.term.cx != 5 {
		t.Fatalf("predicted row %q cursor %d", got, h.term.cx)
	}
	h.server(echo("b", 2, 3) + cupStr(2, 4))
	h.server(echo("c", 2, 4) + cupStr(2, 5))
	h.screensEqual()
}

func TestPredictMispredictionRepaintsServerScreen(t *testing.T) {
	h := newPredHarness(t, config.PredictAlways)
	h.key("a")
	h.server(echo("A", 2, 2) + cupStr(2, 3)) // an uppercasing app: miss
	if h.p.epochConfirmed || h.p.misses != 1 {
		t.Fatalf("confirmed=%v misses=%d", h.p.epochConfirmed, h.p.misses)
	}
	h.screensEqual()
	// Confirm an epoch first, then mispredict a drawn glyph.
	h.p.epochConfirmed = true
	h.key("xy")
	if rowText(h.term, 2)[3:5] != "xy" {
		t.Fatalf("not shown: %q", rowText(h.term, 2))
	}
	h.server("\x1b[1m" + echo("X", 2, 3) + cupStr(2, 4))
	h.screensEqual()
	h.server(echo("Y", 2, 4) + cupStr(2, 5))
	h.screensEqual()
}

func TestPredictDisabledAfterRepeatedMisses(t *testing.T) {
	h := newPredHarness(t, config.PredictAlways)
	col := 2
	for i := 0; i < missLimit; i++ {
		h.key("a")
		h.server(echo("A", 2, col) + cupStr(2, col+1))
		col++
	}
	if !h.p.epochDisabled {
		t.Fatal("not disabled")
	}
	h.key("b")
	if len(h.p.preds) != 0 {
		t.Fatal("predicted while disabled")
	}
	h.key("\r") // a new epoch tries again
	if h.p.epochDisabled {
		t.Fatal("new epoch still disabled")
	}
}

func TestPredictNeverPredictsControlKeysEnterOrPaste(t *testing.T) {
	for _, in := range []string{"\r", "\x03", "\x1b[A", "\x1b", "\t", "\x1b[200~abc\x1b[201~",
		string(bytes.Repeat([]byte("x"), predictMaxChunk+1)), "\xff"} {
		h := newPredHarness(t, config.PredictAlways)
		h.p.epochConfirmed = true
		h.key(in)
		if len(h.p.preds) != 0 || len(h.p.shown) != 0 {
			t.Fatalf("%q predicted %d", in, len(h.p.preds))
		}
		h.screensEqual()
	}
}

func TestPredictTimeoutRetracts(t *testing.T) {
	h := newPredHarness(t, config.PredictAlways)
	h.p.epochConfirmed = true
	h.key("q")
	if _, ok := h.p.deadline(); !ok {
		t.Fatal("no deadline")
	}
	h.now = h.now.Add(h.p.timeout() + time.Millisecond)
	h.tick()
	if len(h.p.preds) != 0 {
		t.Fatal("still pending after timeout")
	}
	h.screensEqual()
}

func TestPredictBackspace(t *testing.T) {
	h := newPredHarness(t, config.PredictAlways)
	h.p.epochConfirmed = true
	h.server(echo("hi", 2, 2) + cupStr(2, 4))
	h.key("x\x7f") // typed then erased before any echo
	if len(h.p.preds) != 0 || rowText(h.term, 2)[4] != ' ' || h.term.cx != 4 {
		t.Fatalf("pending=%d row=%q cx=%d", len(h.p.preds), rowText(h.term, 2), h.term.cx)
	}
	h.key("\x7f") // erase the server's "i"
	if rowText(h.term, 2)[:5] != "  h  " || h.term.cx != 3 {
		t.Fatalf("erase prediction: %q cx=%d", rowText(h.term, 2), h.term.cx)
	}
	h.server("\x1b[3;4H\x1b[K")
	if len(h.p.preds) != 0 || !h.p.epochConfirmed {
		t.Fatal("erase not confirmed")
	}
	h.screensEqual()
}

func TestPredictWideGlyph(t *testing.T) {
	h := newPredHarness(t, config.PredictAlways)
	h.p.epochConfirmed = true
	h.key("中")
	if c := h.term.cell(2, 2); c.s != "中" || h.term.cx != 4 {
		t.Fatalf("cell %+v cx=%d", c, h.term.cx)
	}
	h.server(echo("中", 2, 2) + cupStr(2, 4))
	if len(h.p.preds) != 0 {
		t.Fatal("wide glyph not confirmed")
	}
	h.screensEqual()
	h.key("\xf0\x9f\x98\x80") // emoji: width unsure, never predicted
	if len(h.p.preds) != 0 {
		t.Fatal("emoji predicted")
	}
}

func TestPredictAdaptiveHidesOnFastLink(t *testing.T) {
	h := newPredHarness(t, config.PredictAdaptive)
	h.key("a")
	h.now = h.now.Add(5 * time.Millisecond)
	h.server(echo("a", 2, 2) + cupStr(2, 3))
	h.key("b")
	if len(h.p.shown) != 0 {
		t.Fatal("shown on a 5 ms link")
	}
	h.now = h.now.Add(800 * time.Millisecond) // SRTT 5ms*7/8 + 800ms/8 > 80 ms
	h.server(echo("b", 2, 3) + cupStr(2, 4))
	h.key("c")
	if len(h.p.shown) != 1 || !h.p.shown[0].ul {
		t.Fatalf("slow link: shown=%+v", h.p.shown)
	}
}

func TestPredictNotOverTextOrHiddenCursor(t *testing.T) {
	h := newPredHarness(t, config.PredictAlways)
	h.p.epochConfirmed = true
	h.server("\x1b[3;10Hzz" + cupStr(2, 9)) // cursor on top of existing text
	h.key("a")
	if len(h.p.preds) != 0 {
		t.Fatal("predicted over existing text")
	}
	h.p.newEpoch()
	h.p.epochConfirmed = true
	h.server("\x1b[4;1H\x1b[?25l")
	h.key("a")
	if len(h.p.preds) != 0 {
		t.Fatal("predicted with a hidden cursor")
	}
}

func TestPredictPenSurvivesRetract(t *testing.T) {
	h := newPredHarness(t, config.PredictAlways)
	h.p.epochConfirmed = true
	h.server("\x1b[1;31m") // app leaves a pen set
	h.key("ab")
	h.server("\x1b[3;3HAB\x1b[3;5H") // miss: drawn in the app's pen
	h.screensEqual()
}
