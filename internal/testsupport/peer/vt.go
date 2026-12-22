package peer

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// vtScreen is a minimal model of the remote PTY's screen: enough to know
// where the server's cursor is, what each cell holds and with which pen,
// so local echo prediction (predict.go) can draw on top of it and take
// its drawing back exactly. It never guesses: anything it can't follow
// marks the cursor uncertain (until the next absolute position) and the
// affected cells unknown (until the server draws or erases them again).
type vtScreen struct {
	cols, rows int
	grid       [][]vtCell
	other      [][]vtCell // the inactive buffer (primary while alt is shown)
	alt        bool

	cx, cy   int
	wrapNext bool
	certain  bool // cx/cy are exactly where the real terminal's cursor is
	pen      vtPen

	cursorVisible bool
	autowrap      bool
	originMode    bool
	insertMode    bool
	lrMargins     bool
	top, bot      int
	tabs          []bool

	g0, g1  byte
	gl      int  // 0: G0 in GL, 1: G1 (after SO)
	single  bool // SS2/SS3: the next glyph comes from G2/G3
	saved   vtSaved
	saved47 vtSaved // the cursor 1049 saves on entering the alt screen

	lastGlyph string
	lastWidth int

	// parser
	st      int
	params  []byte
	inter   []byte
	priv    byte
	strKind byte // ']' OSC, 'P' DCS, '_' APC, 'X'/'^' SOS/PM
	strHead []byte
	utf     []byte
}

type vtCell struct {
	s     string // glyph; "" is the right half of a wide glyph
	w     int
	p     vtPen
	known bool
}

// maxGlyphBytes bounds a glyph with its combining marks.
const maxGlyphBytes = 31

type vtSaved struct {
	valid      bool
	cx, cy     int
	wrapNext   bool
	certain    bool
	pen        vtPen
	originMode bool
	g0, g1     byte
	gl         int
}

// vtPen is the SGR state, kept as canonical parameter strings so a cell
// can be repainted with exactly the attributes the server gave it.
type vtPen struct {
	bold, faint, italic, blink, inverse, invisible, strike, overline bool
	ul                                                               string // "", "4", "21", "4:3", ...
	fg, bg, ulc                                                      string // "", "31", "38;5;174", "38:2::1:2:3"
}

func (p vtPen) sgr() string {
	var b strings.Builder
	b.WriteString("\x1b[0")
	add := func(on bool, code string) {
		if on {
			b.WriteByte(';')
			b.WriteString(code)
		}
	}
	add(p.bold, "1")
	add(p.faint, "2")
	add(p.italic, "3")
	add(p.ul != "", p.ul)
	add(p.blink, "5")
	add(p.inverse, "7")
	add(p.invisible, "8")
	add(p.strike, "9")
	add(p.overline, "53")
	add(p.fg != "", p.fg)
	add(p.bg != "", p.bg)
	add(p.ulc != "", p.ulc)
	b.WriteByte('m')
	return b.String()
}

const (
	vtGround = iota
	vtEsc
	vtEscInter
	vtCSI
	vtStr
	vtStrEsc
)

func newVTScreen(cols, rows int) *vtScreen {
	s := &vtScreen{}
	s.reset(cols, rows)
	return s
}

// reset forgets everything: the terminal's content and cursor are unknown.
func (s *vtScreen) reset(cols, rows int) {
	if cols < 1 {
		cols = 1
	}
	if rows < 1 {
		rows = 1
	}
	*s = vtScreen{cols: cols, rows: rows}
	s.grid = newGrid(cols, rows)
	s.other = newGrid(cols, rows)
	s.cursorVisible = true
	s.autowrap = true
	s.top, s.bot = 0, rows-1
	s.tabs = defaultTabs(cols)
	s.g0, s.g1 = 'B', 'B'
}

func newGrid(cols, rows int) [][]vtCell {
	g := make([][]vtCell, rows)
	for i := range g {
		g[i] = make([]vtCell, cols)
	}
	return g
}

func defaultTabs(cols int) []bool {
	t := make([]bool, cols)
	for i := 8; i < cols; i += 8 {
		t[i] = true
	}
	return t
}

// resize: the local terminal changed size and may have reflowed. Nothing
// on it can be trusted until the server repaints and positions the cursor.
// Its modes, pen, saved cursors and a half-read sequence stay.
func (s *vtScreen) resize(cols, rows int) {
	if cols == s.cols && rows == s.rows {
		return
	}
	n := newVTScreen(cols, rows)
	s.cols, s.rows, s.grid, s.other = n.cols, n.rows, n.grid, n.other
	s.cx, s.cy, s.wrapNext, s.certain = 0, 0, false, false
	s.top, s.bot, s.tabs = n.top, n.bot, n.tabs
	// The terminal may have moved what they point at.
	s.saved.certain, s.saved47.certain = false, false
}

// forget marks the whole screen unknown and the cursor uncertain.
func (s *vtScreen) forget() {
	s.markAllUnknown()
	s.certain = false
}

func (s *vtScreen) markAllUnknown() {
	for _, row := range s.grid {
		for i := range row {
			row[i].known = false
		}
	}
}

// plain: glyphs print as themselves (no line-drawing charset in GL).
func (s *vtScreen) plain() bool {
	g := s.g0
	if s.gl == 1 {
		g = s.g1
	}
	return (g == 'B' || g == 'U') && !s.single
}

func (s *vtScreen) cell(row, col int) vtCell {
	if row < 0 || row >= s.rows || col < 0 || col >= s.cols {
		return vtCell{}
	}
	return s.grid[row][col]
}

func (s *vtScreen) blank() vtCell {
	return vtCell{s: " ", w: 1, p: vtPen{bg: s.pen.bg}, known: true}
}

func (s *vtScreen) feed(data []byte) {
	for _, b := range data {
		s.byte1(b)
	}
}

func (s *vtScreen) byte1(b byte) {
	switch s.st {
	case vtGround:
		if len(s.utf) > 0 {
			if b >= 0x80 && b < 0xc0 {
				s.utf = append(s.utf, b)
				if utf8.FullRune(s.utf) {
					r, _ := utf8.DecodeRune(s.utf)
					s.utf = s.utf[:0]
					s.printRune(r)
				}
				return
			}
			s.utf = s.utf[:0]
			s.printRune(utf8.RuneError)
		}
		switch {
		case b == 0x1b:
			s.st, s.inter = vtEsc, s.inter[:0]
		case b < 0x20:
			s.control(b)
		case b == 0x7f:
		case b < 0x80:
			s.printRune(rune(b))
		case b >= 0xc0 && b < 0xf8:
			s.utf = append(s.utf[:0], b)
		default:
			s.printRune(utf8.RuneError)
		}
	case vtEsc:
		s.escape(b)
	case vtEscInter:
		switch {
		case b >= 0x20 && b <= 0x2f:
			s.inter = append(s.inter, b)
		case b >= 0x30 && b <= 0x7e:
			s.escInter(b)
			s.st = vtGround
		case b == 0x1b:
			s.st, s.inter = vtEsc, s.inter[:0]
		case b == 0x18 || b == 0x1a:
			s.st = vtGround
		default:
			s.control(b)
		}
	case vtCSI:
		switch {
		case b >= 0x30 && b <= 0x3f:
			if len(s.params) == 0 && len(s.inter) == 0 && (b == '?' || b == '>' || b == '<' || b == '=') && s.priv == 0 {
				s.priv = b
			} else if len(s.params) < 256 {
				s.params = append(s.params, b)
			} else {
				s.priv = 0xff // overlong: unknowable
			}
		case b >= 0x20 && b <= 0x2f:
			s.inter = append(s.inter, b)
		case b >= 0x40 && b <= 0x7e:
			s.st = vtGround
			s.csi(b)
		case b == 0x1b:
			s.st, s.inter = vtEsc, s.inter[:0]
		case b == 0x18 || b == 0x1a:
			s.st = vtGround
		default:
			s.control(b)
		}
	case vtStr:
		switch b {
		case 0x07:
			if s.strKind == ']' {
				s.endString()
			}
		case 0x1b:
			s.st = vtStrEsc
		case 0x18, 0x1a:
			s.st = vtGround
		default:
			if len(s.strHead) < 8 {
				s.strHead = append(s.strHead, b)
			}
		}
	case vtStrEsc:
		s.endString()
		if b != '\\' {
			s.st, s.inter = vtEsc, s.inter[:0]
			s.escape(b)
		}
	}
}

func (s *vtScreen) endString() {
	s.st = vtGround
	switch s.strKind {
	case 'P': // DCS: sixel graphics draw on the screen
		for _, c := range s.strHead {
			if c >= 0x40 && c <= 0x7e {
				if c == 'q' {
					s.forget()
				}
				break
			}
		}
	case '_': // APC: kitty graphics
		if len(s.strHead) > 0 && s.strHead[0] == 'G' {
			s.forget()
		}
	}
}

func (s *vtScreen) control(b byte) {
	switch b {
	case 0x08: // BS
		if s.cx > 0 {
			if !s.wrapNext {
				s.cx--
			}
		}
		s.wrapNext = false
	case 0x09: // HT
		s.tabForward(1)
	case 0x0a, 0x0b, 0x0c:
		s.linefeed()
	case 0x0d:
		s.cx, s.wrapNext = 0, false
	case 0x0e:
		s.gl = 1
	case 0x0f:
		s.gl = 0
	}
}

func (s *vtScreen) escape(b byte) {
	s.st = vtGround
	switch b {
	case '[':
		s.st, s.params, s.inter, s.priv = vtCSI, s.params[:0], s.inter[:0], 0
	case ']', 'P', '_', 'X', '^':
		s.st, s.strKind, s.strHead = vtStr, b, s.strHead[:0]
	case '7':
		s.saved = s.save()
	case '8':
		s.restore(s.saved)
	case 'D':
		s.linefeed()
	case 'E':
		s.cx = 0
		s.linefeed()
	case 'M':
		s.reverseIndex()
	case 'H':
		if s.cx < s.cols {
			s.tabs[s.cx] = true
		}
	case 'c':
		s.reset(s.cols, s.rows)
		for i := range s.grid {
			for j := range s.grid[i] {
				s.grid[i][j] = s.blank()
			}
		}
		s.certain = true
	case 'N', 'O':
		s.single = true
	case '=', '>', '\\':
	case 0x1b:
		s.st, s.inter = vtEsc, s.inter[:0]
	default:
		if b >= 0x20 && b <= 0x2f {
			s.inter = append(s.inter[:0], b)
			s.st = vtEscInter
			return
		}
		if b < 0x20 {
			s.control(b)
			s.st = vtEsc
			return
		}
		s.forget()
	}
}

func (s *vtScreen) escInter(final byte) {
	switch s.inter[0] {
	case '(':
		s.g0 = final
	case ')':
		s.g1 = final
	case '*', '+', '-', '.', '/', ' ', '%':
	case '#':
		if final == '8' { // DECALN
			for i := range s.grid {
				for j := range s.grid[i] {
					s.grid[i][j] = vtCell{s: "E", w: 1, known: true}
				}
			}
			s.cx, s.cy, s.wrapNext, s.certain = 0, 0, false, true
			s.top, s.bot = 0, s.rows-1
			return
		}
		s.forget()
	default:
		s.forget()
	}
}

func (s *vtScreen) save() vtSaved {
	return vtSaved{valid: true, cx: s.cx, cy: s.cy, wrapNext: s.wrapNext, certain: s.certain,
		pen: s.pen, originMode: s.originMode, g0: s.g0, g1: s.g1, gl: s.gl}
}

func (s *vtScreen) restore(v vtSaved) {
	if !v.valid {
		s.cx, s.cy, s.wrapNext, s.certain = 0, 0, false, true
		s.pen, s.originMode = vtPen{}, false
		s.g0, s.g1, s.gl = 'B', 'B', 0
		return
	}
	s.cx, s.cy, s.wrapNext, s.certain = min(v.cx, s.cols-1), min(v.cy, s.rows-1), v.wrapNext, v.certain
	s.pen, s.originMode, s.g0, s.g1, s.gl = v.pen, v.originMode, v.g0, v.g1, v.gl
}

func (s *vtScreen) linefeed() {
	s.wrapNext = false
	if !s.certain {
		s.markAllUnknown()
	}
	if s.cy == s.bot {
		s.scrollUp(1)
	} else if s.cy < s.rows-1 {
		s.cy++
	}
}

func (s *vtScreen) reverseIndex() {
	s.wrapNext = false
	if !s.certain {
		s.markAllUnknown()
	}
	if s.cy == s.top {
		s.scrollDown(1)
	} else if s.cy > 0 {
		s.cy--
	}
}

func (s *vtScreen) scrollUp(n int) {
	n = min(n, s.bot-s.top+1)
	for i := 0; i < n; i++ {
		row := s.grid[s.top]
		copy(s.grid[s.top:s.bot], s.grid[s.top+1:s.bot+1])
		for j := range row {
			row[j] = s.blank()
		}
		s.grid[s.bot] = row
	}
}

func (s *vtScreen) scrollDown(n int) {
	n = min(n, s.bot-s.top+1)
	for i := 0; i < n; i++ {
		row := s.grid[s.bot]
		copy(s.grid[s.top+1:s.bot+1], s.grid[s.top:s.bot])
		for j := range row {
			row[j] = s.blank()
		}
		s.grid[s.top] = row
	}
}

func (s *vtScreen) tabForward(n int) {
	for ; n > 0 && s.cx < s.cols-1; n-- {
		s.cx++
		for s.cx < s.cols-1 && !s.tabs[s.cx] {
			s.cx++
		}
	}
	s.wrapNext = false
}

func (s *vtScreen) tabBackward(n int) {
	for ; n > 0 && s.cx > 0; n-- {
		s.cx--
		for s.cx > 0 && !s.tabs[s.cx] {
			s.cx--
		}
	}
	s.wrapNext = false
}

func (s *vtScreen) printRune(r rune) {
	w, sure := runeWidth(r)
	glyph := string(r)
	if !sure {
		// The real terminal may advance by a different amount.
		s.forget()
		s.advanceGuess(w)
		return
	}
	if w == 0 {
		// A combining mark joins the glyph before the cursor.
		if s.certain {
			col := s.cx - 1
			if s.wrapNext {
				col = s.cx
			}
			if col >= 0 {
				c := &s.grid[s.cy][col]
				if c.s == "" && col > 0 {
					c = &s.grid[s.cy][col-1]
				}
				if len(c.s)+len(glyph) > maxGlyphBytes {
					c.known = false // terminals keep only so many marks
					return
				}
				c.s += glyph
				s.lastGlyph = c.s
			}
		}
		return
	}
	s.put(glyph, w)
}

// advanceGuess keeps tracking the cursor roughly while uncertain.
func (s *vtScreen) advanceGuess(w int) {
	s.cx += w
	if s.cx >= s.cols {
		s.cx = s.cols - 1
	}
}

func (s *vtScreen) put(glyph string, w int) {
	known := s.plain() && s.certain
	s.single = false
	if !s.certain {
		s.markAllUnknown()
	}
	if s.wrapNext && s.autowrap {
		s.cx = 0
		s.linefeed()
	}
	s.wrapNext = false
	if w == 2 && s.cx == s.cols-1 {
		if !s.autowrap || s.cols < 2 {
			s.forget()
			return
		}
		s.grid[s.cy][s.cx] = s.blank()
		s.cx = 0
		s.linefeed()
	}
	row := s.grid[s.cy]
	if s.insertMode {
		copy(row[s.cx+w:], row[s.cx:s.cols-w])
	}
	// Overwriting half of a wide glyph clears its other half.
	if row[s.cx].s == "" && s.cx > 0 && row[s.cx].known {
		row[s.cx-1] = s.blank()
	}
	if end := s.cx + w; end < s.cols && row[end].s == "" && row[end].known {
		row[end] = s.blank()
	}
	row[s.cx] = vtCell{s: glyph, w: w, p: s.pen, known: known}
	if w == 2 {
		row[s.cx+1] = vtCell{s: "", w: 0, p: s.pen, known: known}
	}
	s.lastGlyph, s.lastWidth = glyph, w
	s.cx += w
	if s.cx >= s.cols {
		s.cx = s.cols - 1
		if s.autowrap {
			s.wrapNext = true
		}
	}
}

// csiArgs splits "1;2:3;;4" into [[1] [2 3] [] [4]] as strings.
func csiArgs(p []byte) [][]string {
	if len(p) == 0 {
		return nil
	}
	var out [][]string
	for _, part := range strings.Split(string(p), ";") {
		out = append(out, strings.Split(part, ":"))
	}
	return out
}

func argN(a [][]string, i, def int) int {
	if i >= len(a) || len(a[i]) == 0 || a[i][0] == "" {
		return def
	}
	n, err := strconv.Atoi(a[i][0])
	if err != nil || n < 0 {
		return def
	}
	if n > 1<<16 {
		n = 1 << 16
	}
	if n == 0 && def > 0 {
		return def
	}
	return n
}

func (s *vtScreen) csi(final byte) {
	if s.priv == 0xff {
		s.forget()
		return
	}
	a := csiArgs(s.params)
	if len(s.inter) > 0 {
		s.csiInter(final, a)
		return
	}
	switch s.priv {
	case '>', '<', '=':
		return // keyboard/report modes: no screen effect
	case '?':
		s.csiPrivate(final, a)
		return
	}
	n := argN(a, 0, 1)
	switch final {
	case 'A':
		s.cursorUp(n)
	case 'B', 'e':
		s.cursorDown(n)
	case 'C', 'a':
		s.cx, s.wrapNext = min(s.cols-1, s.cx+n), false
	case 'D':
		s.cx, s.wrapNext = max(0, s.cx-n), false
	case 'E':
		s.cursorDown(n)
		s.cx = 0
	case 'F':
		s.cursorUp(n)
		s.cx = 0
	case 'G', '`':
		s.cx, s.wrapNext = min(s.cols-1, n-1), false
	case 'H', 'f':
		row, col := argN(a, 0, 1)-1, argN(a, 1, 1)-1
		s.moveTo(row, col)
		s.certain = !s.lrMargins
	case 'd':
		row := n - 1
		if s.originMode {
			row += s.top
		}
		s.cy, s.wrapNext = clamp(row, 0, s.rows-1), false
	case 'J':
		s.eraseDisplay(argN(a, 0, 0))
	case 'K':
		s.eraseLine(argN(a, 0, 0))
	case 'X':
		if !s.certain {
			s.markAllUnknown()
			return
		}
		s.wrapNext = false
		for i := s.cx; i < min(s.cols, s.cx+n); i++ {
			s.grid[s.cy][i] = s.blank()
		}
		s.fixWide(s.cy)
	case '@':
		if !s.certain {
			s.markAllUnknown()
			return
		}
		row := s.grid[s.cy]
		n = min(n, s.cols-s.cx)
		copy(row[s.cx+n:], row[s.cx:s.cols-n])
		for i := s.cx; i < s.cx+n; i++ {
			row[i] = s.blank()
		}
		s.wrapNext = false
		s.fixWide(s.cy)
	case 'P':
		if !s.certain {
			s.markAllUnknown()
			return
		}
		row := s.grid[s.cy]
		n = min(n, s.cols-s.cx)
		copy(row[s.cx:], row[s.cx+n:])
		for i := s.cols - n; i < s.cols; i++ {
			row[i] = s.blank()
		}
		s.wrapNext = false
		s.fixWide(s.cy)
	case 'L', 'M':
		if !s.certain {
			s.markAllUnknown()
			return
		}
		if s.cy < s.top || s.cy > s.bot {
			return
		}
		top := s.top
		s.top = s.cy
		if final == 'L' {
			s.scrollDown(n)
		} else {
			s.scrollUp(n)
		}
		s.top = top
		s.cx, s.wrapNext = 0, false
	case 'S':
		s.scrollUp(n)
	case 'T':
		if len(a) > 1 {
			return // mouse highlight tracking
		}
		s.scrollDown(n)
	case 'b':
		if s.lastGlyph != "" && s.lastWidth > 0 {
			for i := 0; i < min(n, s.cols*s.rows); i++ {
				s.put(s.lastGlyph, s.lastWidth)
			}
		}
	case 'r':
		top, bot := argN(a, 0, 1)-1, argN(a, 1, s.rows)-1
		bot = min(bot, s.rows-1)
		if top < bot {
			s.top, s.bot = top, bot
			s.moveTo(0, 0)
			s.certain = !s.lrMargins
		}
	case 's':
		if s.lrMargins {
			s.forget()
			return
		}
		s.saved = s.save()
	case 'u':
		s.restore(s.saved)
	case 'm':
		s.sgr(a)
	case 'h', 'l':
		on := final == 'h'
		for i := range a {
			switch argN(a, i, 0) {
			case 4:
				s.insertMode = on
			case 20:
				if on {
					s.forget()
				}
			}
		}
	case 'g':
		switch argN(a, 0, 0) {
		case 0:
			s.tabs[s.cx] = false
		case 3:
			for i := range s.tabs {
				s.tabs[i] = false
			}
		}
	case 'I':
		s.tabForward(n)
	case 'Z':
		s.tabBackward(n)
	case 'n', 'c', 't', 'x', 'q', 'i':
		// reports, window ops, printing: no screen change
	default:
		s.forget()
	}
}

func (s *vtScreen) csiInter(final byte, a [][]string) {
	switch string(s.inter) {
	case "!":
		if final == 'p' { // DECSTR
			s.cursorVisible, s.originMode, s.autowrap, s.insertMode = true, false, true, false
			s.top, s.bot = 0, s.rows-1
			s.pen = vtPen{}
			s.g0, s.g1, s.gl = 'B', 'B', 0
			s.saved = vtSaved{}
		}
	case "$":
		switch final {
		case 'r', 't', 'v', 'x', 'z', '{': // rectangular area operations
			s.forget()
		}
	}
}

func (s *vtScreen) csiPrivate(final byte, a [][]string) {
	switch final {
	case 'h', 'l':
		on := final == 'h'
		for i := range a {
			switch argN(a, i, 0) {
			case 3:
				s.forget()
			case 6:
				s.originMode = on
				s.moveTo(0, 0)
			case 7:
				s.autowrap = on
				if !on {
					s.wrapNext = false
				}
			case 25:
				s.cursorVisible = on
			case 47:
				s.switchScreen(on, false, false)
			case 1047:
				s.switchScreen(on, false, !on)
			case 1049:
				if on {
					s.saved47 = s.save()
					s.switchScreen(true, true, false)
				} else {
					s.switchScreen(false, false, false)
					s.restore(s.saved47)
				}
			case 69:
				s.lrMargins = on
				if on {
					s.forget()
				}
			}
		}
	case 'J':
		s.eraseDisplay(argN(a, 0, 0))
	case 'K':
		s.eraseLine(argN(a, 0, 0))
	case 'n', 'u', 'p', 's', 'r', 'S', 'm':
		// reports, save/restore modes, graphics attributes: no screen change
	default:
		s.forget()
	}
}

// switchScreen flips between primary and alternate buffers. clearOnEnter
// blanks the alt buffer on entry; clearAltOnLeave blanks it as we leave.
func (s *vtScreen) switchScreen(toAlt, clearOnEnter, clearAltOnLeave bool) {
	if toAlt == s.alt {
		return
	}
	if !toAlt && clearAltOnLeave {
		for i := range s.grid {
			for j := range s.grid[i] {
				s.grid[i][j] = s.blank()
			}
		}
	}
	s.grid, s.other = s.other, s.grid
	s.alt = toAlt
	if toAlt && clearOnEnter {
		for i := range s.grid {
			for j := range s.grid[i] {
				s.grid[i][j] = s.blank()
			}
		}
	}
}

func (s *vtScreen) moveTo(row, col int) {
	if s.originMode {
		row = clamp(row+s.top, s.top, s.bot)
	} else {
		row = clamp(row, 0, s.rows-1)
	}
	s.cy, s.cx, s.wrapNext = row, clamp(col, 0, s.cols-1), false
}

func (s *vtScreen) cursorUp(n int) {
	lo := 0
	if s.cy >= s.top {
		lo = s.top
	}
	s.cy, s.wrapNext = max(lo, s.cy-n), false
}

func (s *vtScreen) cursorDown(n int) {
	hi := s.rows - 1
	if s.cy <= s.bot {
		hi = s.bot
	}
	s.cy, s.wrapNext = min(hi, s.cy+n), false
}

func (s *vtScreen) eraseDisplay(mode int) {
	switch mode {
	case 2:
		for i := range s.grid {
			for j := range s.grid[i] {
				s.grid[i][j] = s.blank()
			}
		}
	case 0, 1:
		if !s.certain {
			s.markAllUnknown()
			return
		}
		s.eraseLine(mode)
		r0, r1 := s.cy+1, s.rows
		if mode == 1 {
			r0, r1 = 0, s.cy
		}
		for i := r0; i < r1; i++ {
			for j := range s.grid[i] {
				s.grid[i][j] = s.blank()
			}
		}
	}
	s.wrapNext = false
}

func (s *vtScreen) eraseLine(mode int) {
	if !s.certain {
		s.markAllUnknown()
		return
	}
	c0, c1 := s.cx, s.cols
	switch mode {
	case 1:
		c0, c1 = 0, s.cx+1
	case 2:
		c0 = 0
	case 0:
	default:
		return
	}
	for i := c0; i < c1; i++ {
		s.grid[s.cy][i] = s.blank()
	}
	s.wrapNext = false
	s.fixWide(s.cy)
}

// fixWide blanks halves of wide glyphs an edit split apart.
func (s *vtScreen) fixWide(row int) {
	r := s.grid[row]
	for i := range r {
		if r[i].s == "" && r[i].known && (i == 0 || r[i-1].w != 2) {
			r[i] = s.blank()
		}
		if r[i].w == 2 && (i+1 >= len(r) || r[i+1].s != "") {
			r[i] = s.blank()
		}
	}
}

func (s *vtScreen) sgr(a [][]string) {
	if len(a) == 0 {
		s.pen = vtPen{}
		return
	}
	p := &s.pen
	for i := 0; i < len(a); i++ {
		g := a[i]
		code := argN(a, i, 0)
		switch {
		case code == 0:
			*p = vtPen{}
		case code == 1:
			p.bold = true
		case code == 2:
			p.faint = true
		case code == 3:
			p.italic = true
		case code == 4:
			p.ul = "4"
			if len(g) > 1 {
				if g[1] == "0" {
					p.ul = ""
				} else {
					p.ul = "4:" + g[1]
				}
			}
		case code == 5 || code == 6:
			p.blink = true
		case code == 7:
			p.inverse = true
		case code == 8:
			p.invisible = true
		case code == 9:
			p.strike = true
		case code == 21:
			p.ul = "21"
		case code == 22:
			p.bold, p.faint = false, false
		case code == 23:
			p.italic = false
		case code == 24:
			p.ul = ""
		case code == 25:
			p.blink = false
		case code == 27:
			p.inverse = false
		case code == 28:
			p.invisible = false
		case code == 29:
			p.strike = false
		case code >= 30 && code <= 37 || code >= 90 && code <= 97:
			p.fg = strconv.Itoa(code)
		case code == 39:
			p.fg = ""
		case code >= 40 && code <= 47 || code >= 100 && code <= 107:
			p.bg = strconv.Itoa(code)
		case code == 49:
			p.bg = ""
		case code == 53:
			p.overline = true
		case code == 55:
			p.overline = false
		case code == 59:
			p.ulc = ""
		case code == 38 || code == 48 || code == 58:
			var spec string
			if len(g) > 1 {
				spec = strings.Join(g, ":")
			} else if i+1 < len(a) {
				switch argN(a, i+1, 0) {
				case 5:
					if i+2 < len(a) {
						spec = strconv.Itoa(code) + ";5;" + strconv.Itoa(argN(a, i+2, 0))
						i += 2
					}
				case 2:
					if i+4 < len(a) {
						spec = strconv.Itoa(code) + ";2;" + strconv.Itoa(argN(a, i+2, 0)) + ";" +
							strconv.Itoa(argN(a, i+3, 0)) + ";" + strconv.Itoa(argN(a, i+4, 0))
						i += 4
					}
				}
			}
			if spec == "" {
				i = len(a) // malformed: the rest can't be split reliably
				continue
			}
			switch code {
			case 38:
				p.fg = spec
			case 48:
				p.bg = spec
			default:
				p.ulc = spec
			}
		}
	}
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// runeWidth gives the cells r takes, and whether every common terminal
// agrees. Emoji, variation selectors, joiners and unlisted ranges are
// not sure: a terminal may draw them one or two cells wide.
func runeWidth(r rune) (int, bool) {
	switch {
	case r < 0x20 || r >= 0x7f && r < 0xa0:
		return 0, false
	case r < 0x7f:
		return 1, true
	case r == 0xad:
		return 1, false
	case r < 0x300:
		return 1, true
	case r < 0x370:
		return 0, true
	case r >= 0x483 && r <= 0x489:
		return 0, true
	case r < 0x530:
		return 1, true
	case r >= 0x1100 && r <= 0x115f:
		return 2, true
	case r >= 0x1e00 && r <= 0x1fff:
		return 1, true
	case r >= 0x2010 && r <= 0x2027, r >= 0x2030 && r <= 0x205e, r >= 0x2070 && r <= 0x20cf:
		return 1, true
	case r >= 0x2100 && r <= 0x2bff:
		if emojiWide(r) {
			return 2, false
		}
		return 1, true
	case r >= 0x2e80 && r <= 0x303e, r >= 0x3041 && r <= 0x33ff, r >= 0x3400 && r <= 0x4dbf,
		r >= 0x4e00 && r <= 0x9fff, r >= 0xa000 && r <= 0xa4cf, r >= 0xac00 && r <= 0xd7a3,
		r >= 0xf900 && r <= 0xfaff, r >= 0xfe30 && r <= 0xfe4f, r >= 0xff01 && r <= 0xff60,
		r >= 0xffe0 && r <= 0xffe6, r >= 0x20000 && r <= 0x3fffd:
		return 2, true
	case r >= 0xff61 && r <= 0xffdc:
		return 1, true
	}
	return 1, false
}

// emojiWide: symbols in U+2100–U+2BFF with emoji presentation (East Asian
// Width W since Unicode 9); older terminals still draw them narrow.
func emojiWide(r rune) bool {
	for _, rg := range [...][2]rune{
		{0x231a, 0x231b}, {0x2329, 0x232a}, {0x23e9, 0x23ec}, {0x23f0, 0x23f0}, {0x23f3, 0x23f3},
		{0x25fd, 0x25fe}, {0x2614, 0x2615}, {0x2648, 0x2653}, {0x267f, 0x267f}, {0x2693, 0x2693},
		{0x26a1, 0x26a1}, {0x26aa, 0x26ab}, {0x26bd, 0x26be}, {0x26c4, 0x26c5}, {0x26ce, 0x26ce},
		{0x26d4, 0x26d4}, {0x26ea, 0x26ea}, {0x26f2, 0x26f3}, {0x26f5, 0x26f5}, {0x26fa, 0x26fa},
		{0x26fd, 0x26fd}, {0x2705, 0x2705}, {0x270a, 0x270b}, {0x2728, 0x2728}, {0x274c, 0x274c},
		{0x274e, 0x274e}, {0x2753, 0x2755}, {0x2757, 0x2757}, {0x2795, 0x2797}, {0x27b0, 0x27b0},
		{0x27bf, 0x27bf}, {0x2b1b, 0x2b1c}, {0x2b50, 0x2b50}, {0x2b55, 0x2b55},
	} {
		if r >= rg[0] && r <= rg[1] {
			return true
		}
	}
	return false
}
