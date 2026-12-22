package peer

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestCompareHelper is no test: the Rust client runs it to compare its
// screen model and echo prediction with ours (client/crates/pty/src/compare.rs).
// It answers each JSON line on stdin with one on stdout.
func TestCompareHelper(t *testing.T) {
	if os.Getenv("SUB2AGENT_COMPARE") != "1" {
		t.Skip("run by the Rust client's tests")
	}
	var p *predictor
	var now time.Time
	in, out := bufio.NewReader(os.Stdin), json.NewEncoder(os.Stdout)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		var q struct {
			Op         string
			Cols, Rows int
			Data       []byte
			Mode       string
			At         int64 // microseconds
		}
		if err := json.Unmarshal(line, &q); err != nil {
			t.Fatal(err)
		}
		now = time.Unix(1000, 0).Add(time.Duration(q.At) * time.Microsecond)
		var wrote []byte
		switch q.Op {
		case "new":
			p = newPredictor(q.Mode, q.Cols, q.Rows)
			p.now = func() time.Time { return now }
		case "server":
			wrote = p.server(q.Data)
		case "key":
			wrote = p.key(q.Data)
		case "tick":
			wrote = p.tick()
		case "status":
			wrote = p.retract()
			p.newEpoch()
			p.scr.forget()
		case "resize":
			p.resize(q.Cols, q.Rows)
		default:
			t.Fatalf("unknown op %q", q.Op)
		}
		if err := out.Encode(map[string]any{"wrote": append([]byte{}, wrote...), "state": p.dump()}); err != nil {
			t.Fatal(err)
		}
	}
}

func (p *predictor) dump() string {
	var b strings.Builder
	fmt.Fprintf(&b, "epoch %t %t %d srtt %d %t %t moved %t blocked %t", p.epochConfirmed, p.epochDisabled,
		p.misses, p.srtt, p.display, p.underlne, p.moved, p.blocked)
	if p.blocked {
		fmt.Fprintf(&b, " %d,%d", p.blockedAt[0], p.blockedAt[1])
	}
	for _, r := range p.preds {
		fmt.Fprintf(&b, "\npredicted %d,%d+%d %x %t", r.row, r.col, r.w, r.glyph, r.erase)
	}
	for _, c := range p.shown {
		fmt.Fprintf(&b, "\nshown %d,%d %x %t", c.row, c.col, c.glyph, c.ul)
	}
	return b.String() + "\n" + p.scr.dump()
}

func (s *vtScreen) dump() string {
	var b strings.Builder
	fmt.Fprintf(&b, "cursor %d,%d wrap %t certain %t pen %x\n", s.cy, s.cx, s.wrapNext, s.certain, s.pen.sgr())
	fmt.Fprintf(&b, "modes %t %t %t %t %t region %d-%d charsets %d %d %d %t\n", s.cursorVisible, s.autowrap,
		s.originMode, s.insertMode, s.lrMargins, s.top, s.bot, s.g0, s.g1, s.gl, s.single)
	for _, v := range []vtSaved{s.saved, s.saved47} {
		if v.valid {
			fmt.Fprintf(&b, "saved %d,%d %t %t %x\n", v.cy, v.cx, v.wrapNext, v.certain, v.pen.sgr())
		}
	}
	if s.lastWidth > 0 {
		fmt.Fprintf(&b, "last %x %d\n", s.lastGlyph, s.lastWidth)
	}
	b.WriteString("tabs")
	for i, on := range s.tabs {
		if on {
			fmt.Fprintf(&b, " %d", i)
		}
	}
	fmt.Fprintf(&b, "\nalt %t", s.alt)
	for _, grid := range [][][]vtCell{s.grid, s.other} {
		for _, row := range grid {
			b.WriteString("\n")
			pen := ""
			for _, c := range row {
				if g := c.p.sgr(); g != pen {
					pen = g
					b.WriteString("<" + g[1:] + ">")
				}
				if !c.known {
					b.WriteString("?")
				}
				fmt.Fprintf(&b, "%s|", c.s)
				if c.w != 1 {
					fmt.Fprintf(&b, "%d", c.w)
				}
			}
		}
	}
	return b.String()
}
