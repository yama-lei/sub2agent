package peer

import "testing"

func rowText(s *vtScreen, row int) string {
	out := ""
	for _, c := range s.grid[row] {
		if !c.known {
			out += "?"
		} else {
			out += c.s
		}
	}
	return out
}

// The exact bytes Claude Code sent for the first typed key on a800
// (2026-12-09): absolute moves, the caret is the real cursor.
func TestVTFollowsClaudeKeystrokeFrame(t *testing.T) {
	s := newVTScreen(100, 30)
	if s.certain {
		t.Fatal("cursor certain before any absolute position")
	}
	s.feed([]byte("\x1b[2J\x1b[28;3H\x1b[?25h"))
	if !s.certain || s.cy != 27 || s.cx != 2 {
		t.Fatalf("cursor %d,%d certain=%v", s.cy, s.cx, s.certain)
	}
	s.feed([]byte("\x1b(B\x0f\x1b[?2004h\x1b[?1000h\x1b[?1006h\x1b[?25l\x1b[H\r\x1b[2C\x1b[27Ba\x1b[K\x1b[30;1H\x1b[28;4H\x1b[?25h"))
	if c := s.cell(27, 2); c.s != "a" || !c.known {
		t.Fatalf("cell = %+v", c)
	}
	if !s.certain || s.cy != 27 || s.cx != 3 || !s.cursorVisible || !s.plain() {
		t.Fatalf("after frame: cursor %d,%d certain=%v visible=%v", s.cy, s.cx, s.certain, s.cursorVisible)
	}
	s.feed([]byte("\x1b[?25l\x1b[H\r\x1b[3C\x1b[27B\xe4\xb8\xad\x1b[30;1H\x1b[28;6H\x1b[?25h"))
	if c, tail := s.cell(27, 3), s.cell(27, 4); c.s != "中" || c.w != 2 || tail.s != "" {
		t.Fatalf("wide glyph cells %+v %+v", c, tail)
	}
}

func TestVTOutputBeforeAbsolutePositionIsUnknown(t *testing.T) {
	s := newVTScreen(20, 5)
	s.feed([]byte("hello\r\n"))
	if s.certain || s.cell(0, 0).known {
		t.Fatal("relative output before a CUP was trusted")
	}
	s.feed([]byte("\x1b[1;1Hhi"))
	if !s.certain || rowText(s, 0)[:2] != "hi" {
		t.Fatalf("row0 = %q", rowText(s, 0))
	}
}

func TestVTUnsureWidthMakesCursorUncertain(t *testing.T) {
	s := newVTScreen(20, 5)
	s.feed([]byte("\x1b[2J\x1b[1;1Hok"))
	s.feed([]byte("\xf0\x9f\x98\x80")) // emoji: one or two cells depending on the terminal
	if s.certain {
		t.Fatal("emoji kept the cursor certain")
	}
	s.feed([]byte("\x1b[3;4H"))
	if !s.certain || s.cy != 2 || s.cx != 3 {
		t.Fatal("CUP did not restore certainty")
	}
	if s.cell(0, 0).known {
		t.Fatal("cells stayed known after the cursor was lost")
	}
}

func TestVTEraseInsertDeleteAndScrollRegion(t *testing.T) {
	s := newVTScreen(10, 4)
	s.feed([]byte("\x1b[2J\x1b[1;1Habcdef"))
	s.feed([]byte("\x1b[1;3H\x1b[2@")) // insert 2 blanks at col 2
	if got := rowText(s, 0); got != "ab  cdef  " {
		t.Fatalf("ICH: %q", got)
	}
	s.feed([]byte("\x1b[1;1H\x1b[3P")) // delete 3
	if got := rowText(s, 0); got != " cdef     " {
		t.Fatalf("DCH: %q", got)
	}
	s.feed([]byte("\x1b[1;3H\x1b[K"))
	if got := rowText(s, 0); got != " c        " {
		t.Fatalf("EL: %q", got)
	}
	// Scroll region rows 2-3: LF at row 3 scrolls only rows 2-3.
	s.feed([]byte("\x1b[4;1Hlast\x1b[2;3r\x1b[2;1Htwo\x1b[3;1Hthree\n"))
	if rowText(s, 1)[:5] != "three" || rowText(s, 3)[:4] != "last" || s.cy != 2 {
		t.Fatalf("region scroll: %q %q %q cy=%d", rowText(s, 1), rowText(s, 2), rowText(s, 3), s.cy)
	}
}

func TestVTAltScreenKeepsPrimary(t *testing.T) {
	s := newVTScreen(10, 3)
	s.feed([]byte("\x1b[2J\x1b[2;2Hprim"))
	s.feed([]byte("\x1b[?1049h"))
	if rowText(s, 1) != "          " {
		t.Fatalf("alt not cleared: %q", rowText(s, 1))
	}
	s.feed([]byte("\x1b[1;1Halt\x1b[?1049l"))
	if rowText(s, 1)[1:5] != "prim" || s.cy != 1 || s.cx != 5 {
		t.Fatalf("primary %q cursor %d,%d", rowText(s, 1), s.cy, s.cx)
	}
}

func TestVTPendingWrap(t *testing.T) {
	s := newVTScreen(5, 3)
	s.feed([]byte("\x1b[2J\x1b[1;1Habcde"))
	if !s.wrapNext || s.cx != 4 {
		t.Fatalf("wrapNext=%v cx=%d", s.wrapNext, s.cx)
	}
	s.feed([]byte("f"))
	if s.cy != 1 || s.cx != 1 || s.cell(1, 0).s != "f" {
		t.Fatalf("wrap: cursor %d,%d", s.cy, s.cx)
	}
}

func TestVTPenIsCanonical(t *testing.T) {
	s := newVTScreen(10, 2)
	s.feed([]byte("\x1b[1;38;5;174mx\x1b[39my\x1b[48:2::1:2:3mz\x1b[0m"))
	s.feed([]byte("\x1b[1;1H")) // make it certain; pens above were tracked regardless
	s.feed([]byte("\x1b[1;38;5;174mA\x1b[39mB\x1b[22;7mC"))
	if g := s.cell(0, 0).p.sgr(); g != "\x1b[0;1;38;5;174m" {
		t.Fatalf("A pen %q", g)
	}
	if g := s.cell(0, 1).p.sgr(); g != "\x1b[0;1m" {
		t.Fatalf("B pen %q", g)
	}
	if g := s.cell(0, 2).p.sgr(); g != "\x1b[0;7m" {
		t.Fatalf("C pen %q", g)
	}
}

func TestVTStringsAndGraphics(t *testing.T) {
	s := newVTScreen(10, 2)
	s.feed([]byte("\x1b[2J\x1b[1;1H\x1b]0;title\x07\x1b]8;;http://x\x1b\\ab"))
	if !s.certain || rowText(s, 0)[:2] != "ab" {
		t.Fatalf("OSC disturbed the screen: %q", rowText(s, 0))
	}
	s.feed([]byte("\x1bPq#0;2;0;0;0~~\x1b\\"))
	if s.certain {
		t.Fatal("sixel graphics kept the screen trusted")
	}
}

func TestVTLineDrawingCharsetCellsUnknown(t *testing.T) {
	s := newVTScreen(10, 2)
	s.feed([]byte("\x1b[2J\x1b[1;1H\x1b(0qq\x1b(Bok"))
	if s.cell(0, 0).known || !s.cell(0, 2).known {
		t.Fatalf("charset tracking wrong: %q", rowText(s, 0))
	}
}

// A resize dropped the saved cursor, so leaving the alternate screen put
// the model's cursor at the top left and called that certain; predictions
// were then drawn there.
func TestVTResizeInAltScreenLeavesCursorUncertain(t *testing.T) {
	for _, seq := range [][2]string{{"\x1b[?1049h", "\x1b[?1049l"}, {"\x1b7", "\x1b8"}} {
		s := newVTScreen(20, 5)
		s.feed([]byte("\x1b[2J\x1b[3;4H" + seq[0] + "\x1b[1;1H"))
		s.resize(30, 6)
		s.feed([]byte(seq[1]))
		if s.certain {
			t.Errorf("%q after a resize: cursor %d,%d called certain", seq[1], s.cy, s.cx)
		}
	}
}

// A resize between two halves of a sequence lost the first half, and the
// pen then differed from the terminal's.
func TestVTResizeKeepsHalfReadSequence(t *testing.T) {
	s := newVTScreen(20, 5)
	s.feed([]byte("\x1b[2J\x1b[3"))
	s.resize(30, 6)
	s.feed([]byte("1m\x1b[1;1Hx"))
	if g := s.cell(0, 0).p.sgr(); g != "\x1b[0;31m" {
		t.Errorf("pen %q", g)
	}
}

// Every combining mark was added to the cell: output of nothing else grew
// it without limit, copying it each time.
func TestVTEndlessCombiningMarksDoNotGrowACell(t *testing.T) {
	s := newVTScreen(20, 5)
	s.feed([]byte("\x1b[2J\x1b[1;1He"))
	for i := 0; i < 1000; i++ {
		s.feed([]byte("\u0301"))
	}
	if c := s.cell(0, 0); len(c.s) > 31 || c.known {
		t.Errorf("the cell holds %d bytes, known=%v", len(c.s), c.known)
	}
}
