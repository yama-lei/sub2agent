package client

import (
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bayma888/sub2agent/internal/config"
)

// predictor is local echo prediction ("mosh mode", spec §8.4): it draws
// the glyphs a typed key will most likely produce before the remote PTY
// echoes them, and takes the drawing back whenever the server's own
// output arrives, so the terminal always ends up showing exactly what the
// server drew. Ideas from mosh (no code: mosh is GPL-3.0).
//
// All methods run under Overlay.mu and return the bytes to write to the
// terminal.
type predictor struct {
	mode string
	scr  *vtScreen
	now  func() time.Time

	preds []prediction
	shown []shownCell
	moved bool // the real cursor is not at the server cursor

	epochConfirmed bool // tentative until one prediction of this epoch is confirmed
	epochDisabled  bool
	misses         int

	blocked   bool // a typed key wasn't predicted: the predicted cursor is unknown
	blockedAt [2]int

	srtt     time.Duration
	haveRTT  bool
	display  bool // adaptive: SRTT is high enough to show predictions
	underlne bool // SRTT is high enough to flag predictions
}

type prediction struct {
	row, col, w int
	glyph       string // " " for an erase
	erase       bool
	orig        vtCell
	t           time.Time
}

type shownCell struct {
	row, col int
	glyph    string
	ul       bool
}

const (
	missLimit       = 3
	predictMaxChunk = 64
	displayOn       = 30 * time.Millisecond
	displayOff      = 20 * time.Millisecond
	flagOn          = 80 * time.Millisecond
	flagOff         = 50 * time.Millisecond
)

func newPredictor(mode string, cols, rows int) *predictor {
	return &predictor{mode: mode, scr: newVTScreen(cols, rows), now: time.Now}
}

// timeout is how long a prediction may wait for its echo.
func (p *predictor) timeout() time.Duration {
	t := 4 * p.srtt
	if t < 1500*time.Millisecond {
		t = 1500 * time.Millisecond
	}
	if t > 5*time.Second {
		t = 5 * time.Second
	}
	return t
}

// deadline is when the oldest pending prediction times out.
func (p *predictor) deadline() (time.Time, bool) {
	if len(p.preds) == 0 {
		return time.Time{}, false
	}
	return p.preds[0].t.Add(p.timeout()), true
}

// server handles one chunk of remote PTY output.
func (p *predictor) server(data []byte) []byte {
	out := p.retract()
	out = append(out, data...)
	p.scr.feed(data)
	p.judge()
	return append(out, p.render()...)
}

// tick judges timeouts with no new output.
func (p *predictor) tick() []byte {
	p.judge()
	return p.render()
}

// key predicts what typing chunk will draw.
func (p *predictor) key(chunk []byte) []byte {
	if len(chunk) > predictMaxChunk {
		p.newEpoch()
		return p.render()
	}
	for len(chunk) > 0 {
		r, n := utf8.DecodeRune(chunk)
		chunk = chunk[n:]
		switch {
		case r == utf8.RuneError && n <= 1:
			p.newEpoch()
			return p.render()
		case r == 0x7f || r == 0x08:
			p.predictErase()
		case r < 0x20 || r >= 0x80 && r < 0xa0:
			p.newEpoch() // Enter, control keys, escape sequences, pastes
			return p.render()
		default:
			p.predictGlyph(r)
		}
	}
	return p.render()
}

// newEpoch drops every pending prediction: after a control key the app's
// next screen is anyone's guess. The new epoch stays tentative until one
// of its predictions is confirmed.
func (p *predictor) newEpoch() {
	p.preds = nil
	p.epochConfirmed, p.epochDisabled, p.misses = false, false, 0
	p.blocked = false
}

// usable: the server's screen is in a state predictions can be drawn on
// and taken back from exactly.
func (p *predictor) usable() bool {
	s := p.scr
	return s.certain && s.cursorVisible && !s.wrapNext && s.plain() && !s.insertMode &&
		!s.originMode && !s.lrMargins
}

// cursor is where the next typed glyph is predicted to go.
func (p *predictor) cursor() (int, int) {
	if n := len(p.preds); n > 0 {
		last := p.preds[n-1]
		if last.erase {
			return last.row, last.col
		}
		return last.row, last.col + last.w
	}
	return p.scr.cy, p.scr.cx
}

func (p *predictor) block() {
	if !p.blocked {
		p.blocked = true
		p.blockedAt = [2]int{}
		p.blockedAt[0], p.blockedAt[1] = p.cursor()
	}
}

func blankCell(c vtCell) bool { return c.known && c.s == " " }

func (p *predictor) predictGlyph(r rune) {
	w, sure := runeWidth(r)
	if p.epochDisabled || p.blocked || !sure || w == 0 || !p.usable() {
		p.block()
		return
	}
	row, col := p.cursor()
	if col+w > p.scr.cols {
		p.block()
		return
	}
	for i := col; i < col+w; i++ {
		if !blankCell(p.scr.cell(row, i)) {
			p.block()
			return
		}
	}
	p.preds = append(p.preds, prediction{row: row, col: col, w: w, glyph: string(r),
		orig: p.scr.cell(row, col), t: p.now()})
}

func (p *predictor) predictErase() {
	if p.epochDisabled || p.blocked || !p.usable() {
		p.block()
		return
	}
	if n := len(p.preds); n > 0 && !p.preds[n-1].erase {
		p.preds = p.preds[:n-1] // render repaints its cell from the server's screen
		return
	}
	row, col := p.cursor()
	// Only at the end of the text: every cell from the cursor on is blank.
	for i := col; i < p.scr.cols; i++ {
		if !blankCell(p.scr.cell(row, i)) {
			p.block()
			return
		}
	}
	head := col - 1
	if head < 0 {
		p.block()
		return
	}
	c := p.scr.cell(row, head)
	if c.s == "" && head > 0 {
		head--
		c = p.scr.cell(row, head)
	}
	if !c.known || c.s == " " || c.s == "" {
		p.block()
		return
	}
	p.preds = append(p.preds, prediction{row: row, col: head, w: max(c.w, 1), glyph: " ", erase: true,
		orig: c, t: p.now()})
}

// judge confirms or rejects pending predictions against the server's screen.
func (p *predictor) judge() {
	now := p.now()
	if !p.scr.certain {
		// A chunk may end mid-frame (cursor hidden or parked): that only
		// pauses showing. Losing track of the cursor ends the predictions.
		p.preds = nil
	}
	for len(p.preds) > 0 {
		pr := p.preds[0]
		c := p.scr.cell(pr.row, pr.col)
		var ok, miss bool
		switch {
		case !c.known:
			miss = true
		case pr.erase && c.s == " ", !pr.erase && c.s == pr.glyph && c.w == pr.w:
			ok = true
		case c.s != pr.orig.s:
			miss = true
		case now.Sub(pr.t) > p.timeout():
			miss = true
		}
		if ok {
			p.sample(now.Sub(pr.t))
			p.epochConfirmed, p.misses = true, 0
			p.preds = p.preds[1:]
			continue
		}
		if miss {
			p.preds = nil
			if p.misses++; p.misses >= missLimit {
				p.epochDisabled = true
			}
		}
		break
	}
	if p.blocked && len(p.preds) == 0 && p.usable() && (p.scr.cy != p.blockedAt[0] || p.scr.cx != p.blockedAt[1]) {
		p.blocked = false
	}
}

func (p *predictor) sample(d time.Duration) {
	if !p.haveRTT {
		p.srtt, p.haveRTT = d, true
	} else {
		p.srtt = p.srtt*7/8 + d/8
	}
	if p.srtt > displayOn {
		p.display = true
	} else if p.srtt < displayOff {
		p.display = false
	}
	if p.srtt > flagOn {
		p.underlne = true
	} else if p.srtt < flagOff {
		p.underlne = false
	}
}

func (p *predictor) showing() bool {
	if p.mode == config.PredictNever || !p.epochConfirmed || p.epochDisabled || !p.usable() {
		return false
	}
	return p.mode == config.PredictAlways || p.display
}

func cup(b *strings.Builder, row, col int) {
	b.WriteString("\x1b[")
	b.WriteString(strconv.Itoa(row + 1))
	b.WriteByte(';')
	b.WriteString(strconv.Itoa(col + 1))
	b.WriteByte('H')
}

// repaint draws the server's cell at (row, col) again.
func (p *predictor) repaint(b *strings.Builder, row, col int) {
	c := p.scr.cell(row, col)
	if c.s == "" && col > 0 {
		col--
		c = p.scr.cell(row, col)
	}
	cup(b, row, col)
	b.WriteString(c.p.sgr())
	if c.s == "" {
		b.WriteByte(' ')
	} else {
		b.WriteString(c.s)
	}
}

// retract takes every shown prediction back, leaving the terminal exactly
// as the server drew it: cells, cursor and pen.
func (p *predictor) retract() []byte {
	if len(p.shown) == 0 && !p.moved {
		return nil
	}
	var b strings.Builder
	for _, sc := range p.shown {
		p.repaint(&b, sc.row, sc.col)
		if sc.glyph != "" {
			if w, _ := runeWidth([]rune(sc.glyph)[0]); w == 2 {
				p.repaint(&b, sc.row, sc.col+1)
			}
		}
	}
	cup(&b, p.scr.cy, p.scr.cx)
	b.WriteString(p.scr.pen.sgr())
	p.shown, p.moved = nil, false
	return []byte(b.String())
}

// render brings the terminal from what is shown to what should be shown.
func (p *predictor) render() []byte {
	var want []shownCell
	if p.showing() {
		for _, pr := range p.preds {
			want = append(want, shownCell{row: pr.row, col: pr.col, glyph: pr.glyph, ul: p.underlne})
		}
	}
	var b strings.Builder
	wrote := false
	// Take back what is no longer wanted.
	for _, sc := range p.shown {
		keep := false
		for _, wc := range want {
			if wc == sc {
				keep = true
				break
			}
		}
		if !keep {
			p.repaint(&b, sc.row, sc.col)
			if w, _ := runeWidth([]rune(sc.glyph)[0]); w == 2 {
				p.repaint(&b, sc.row, sc.col+1)
			}
			wrote = true
		}
	}
	for _, wc := range want {
		already := false
		for _, sc := range p.shown {
			if sc == wc {
				already = true
				break
			}
		}
		if already {
			continue
		}
		cup(&b, wc.row, wc.col)
		if wc.ul {
			b.WriteString("\x1b[0;4m")
		} else {
			b.WriteString("\x1b[0m")
		}
		b.WriteString(wc.glyph)
		wrote = true
	}
	p.shown = want
	if !wrote {
		return nil
	}
	if len(want) > 0 {
		row, col := p.cursor()
		cup(&b, row, min(col, p.scr.cols-1))
		p.moved = row != p.scr.cy || col != p.scr.cx
	} else {
		cup(&b, p.scr.cy, p.scr.cx)
		p.moved = false
	}
	b.WriteString(p.scr.pen.sgr())
	return []byte(b.String())
}

// resize: the terminal changed size; whatever was drawn can't be taken
// back reliably, and the server repaints on SIGWINCH anyway.
func (p *predictor) resize(cols, rows int) {
	p.scr.resize(cols, rows)
	p.preds, p.shown, p.moved = nil, nil, false
	p.epochConfirmed, p.epochDisabled, p.misses, p.blocked = false, false, 0, false
}
