package client

import (
	"io"
	"sync"
	"time"

	"github.com/bayma888/sub2agent/internal/config"
)

// Screen owns the local terminal in PTY mode: remote PTY bytes, local echo
// predictions (dev-docs/spec.md §8.4) and sub's own status lines all go out
// through it, so they never interleave.
type Screen struct {
	out io.Writer

	mu    sync.Mutex
	pred  *predictor // local echo prediction; nil passes output through untouched
	timer *time.Timer
}

// NewScreen creates a PTY output renderer writing to out.
func NewScreen(out io.Writer) *Screen {
	return &Screen{out: out}
}

// WritePTY renders incoming remote PTY bytes.
func (s *Screen) WritePTY(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pred != nil {
		s.write(s.pred.server(data))
		s.arm()
		return
	}
	_, _ = s.out.Write(data)
}

// Status writes one of sub's own lines. Predictions come off the screen
// first, and the screen model goes unknown, since the remote program never
// sees the line.
func (s *Screen) Status(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pred != nil {
		s.write(s.pred.retract())
		s.pred.newEpoch()
		s.pred.scr.forget()
		s.arm()
	}
	writeStatus(s.out, msg)
}

// EnablePrediction turns on local echo prediction (spec §8.4) for a
// terminal of cols x rows. Mode "never" leaves output untouched.
func (s *Screen) EnablePrediction(mode string, cols, rows int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if mode == "" || mode == config.PredictNever {
		s.pred = nil
		return
	}
	s.pred = newPredictor(mode, cols, rows)
}

// Resize tells the predictor the local terminal changed size.
func (s *Screen) Resize(cols, rows int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pred != nil {
		s.pred.resize(cols, rows)
		s.arm()
	}
}

// KeyTyped draws the predicted echo of a chunk about to be sent as pty_in.
func (s *Screen) KeyTyped(chunk []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pred == nil {
		return
	}
	s.write(s.pred.key(chunk))
	s.arm()
}

func (s *Screen) write(b []byte) {
	if len(b) > 0 {
		_, _ = s.out.Write(b)
	}
}

// arm schedules the next prediction timeout check. Caller holds mu.
func (s *Screen) arm() {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if s.pred == nil {
		return
	}
	if at, ok := s.pred.deadline(); ok {
		s.timer = time.AfterFunc(time.Until(at)+time.Millisecond, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.pred == nil {
				return
			}
			s.write(s.pred.tick())
			s.arm()
		})
	}
}
