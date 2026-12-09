// Package client implements the sub / sub2agent local runtime: WSS framing,
// raw TTY passthrough, lossless local permission overlay, bracketed-paste
// attachment staging, local clipboard responder, and Reverse-MCP execution.
package client

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/bayma888/sub2agent/internal/config"
	"github.com/bayma888/sub2agent/internal/tools"
)

const (
	enterAltScreen = "\x1b[?1049h"
	exitAltScreen  = "\x1b[?1049l"
)

// Overlay mediates stdout between remote PTY bytes and zero-corruption local
// permission approval prompts.
type Overlay struct {
	out           io.Writer
	requestBounce func() // sends cols-1 -> cols resize bounce when remote uses alt-screen

	mu          sync.Mutex
	inAltScreen bool
	prompting   bool
	buffered    bytes.Buffer
	keyCh       chan byte

	pred  *predictor // local echo prediction; nil passes output through untouched
	timer *time.Timer
}

// NewOverlay creates a PTY output renderer with lossless local modal support.
func NewOverlay(out io.Writer, requestBounce func()) *Overlay {
	return &Overlay{
		out:           out,
		requestBounce: requestBounce,
		keyCh:         make(chan byte, 16),
	}
}

// WritePTY renders incoming remote PTY bytes, or buffers them while a local
// permission prompt owns the terminal.
func (o *Overlay) WritePTY(data []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if bytes.Contains(data, []byte(enterAltScreen)) {
		o.inAltScreen = true
	}
	if bytes.Contains(data, []byte(exitAltScreen)) {
		o.inAltScreen = false
	}
	if o.prompting {
		o.buffered.Write(data)
		return
	}
	if o.pred != nil {
		o.write(o.pred.server(data))
		o.arm()
		return
	}
	_, _ = o.out.Write(data)
}

// EnablePrediction turns on local echo prediction (spec §8.4) for a
// terminal of cols x rows. Mode "never" leaves output untouched.
func (o *Overlay) EnablePrediction(mode string, cols, rows int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if mode == "" || mode == config.PredictNever {
		o.pred = nil
		return
	}
	o.pred = newPredictor(mode, cols, rows)
}

// Resize tells the predictor the local terminal changed size.
func (o *Overlay) Resize(cols, rows int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.pred != nil {
		o.pred.resize(cols, rows)
		o.arm()
	}
}

// KeyTyped draws the predicted echo of a chunk about to be sent as pty_in.
func (o *Overlay) KeyTyped(chunk []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.pred == nil || o.prompting {
		return
	}
	o.write(o.pred.key(chunk))
	o.arm()
}

func (o *Overlay) write(b []byte) {
	if len(b) > 0 {
		_, _ = o.out.Write(b)
	}
}

// arm schedules the next prediction timeout check. Caller holds mu.
func (o *Overlay) arm() {
	if o.timer != nil {
		o.timer.Stop()
		o.timer = nil
	}
	if o.pred == nil {
		return
	}
	if at, ok := o.pred.deadline(); ok {
		o.timer = time.AfterFunc(time.Until(at)+time.Millisecond, func() {
			o.mu.Lock()
			defer o.mu.Unlock()
			if o.pred == nil || o.prompting {
				return
			}
			o.write(o.pred.tick())
			o.arm()
		})
	}
}

// FeedKey routes a local keypress to an active modal prompt if one is open;
// returns true if consumed by the overlay (must not be forwarded to remote PTY).
func (o *Overlay) FeedKey(b []byte) bool {
	o.mu.Lock()
	active := o.prompting
	o.mu.Unlock()
	if !active {
		return false
	}
	for _, ch := range b {
		select {
		case o.keyCh <- ch:
		default:
		}
	}
	return true
}

// Prompt displays a clean, server-unforgeable local approval box without
// corrupting the remote TUI screen.
func (o *Overlay) Prompt(ctx context.Context, req tools.PromptRequest) (tools.ApprovalAction, string) {
	o.mu.Lock()
	if o.pred != nil {
		// Take predictions off the screen before it is saved or cleared.
		o.write(o.pred.retract())
		o.pred.newEpoch()
		o.arm()
	}
	o.prompting = true
	remoteAlt := o.inAltScreen
	// Drain stale keys.
	for len(o.keyCh) > 0 {
		<-o.keyCh
	}
	if remoteAlt {
		_, _ = o.out.Write([]byte("\x1b[2J\x1b[H"))
	} else {
		_, _ = o.out.Write([]byte(enterAltScreen + "\x1b[2J\x1b[H"))
	}

	var ui strings.Builder
	ui.WriteString("\r\n\x1b[1;33m╭─ sub2agent Local Permission Gate ─────────────────────────────╮\x1b[0m\r\n")
	fmt.Fprintf(&ui, "│ Tool   : \x1b[1m%s\x1b[0m\r\n", req.Tool)
	if req.Path != "" {
		fmt.Fprintf(&ui, "│ Path   : %s\r\n", req.Path)
	}
	if req.Command != "" {
		fmt.Fprintf(&ui, "│ Command: %s\r\n", req.Command)
	}
	ui.WriteString("├─ Actions ─────────────────────────────────────────────────────┤\r\n")
	ui.WriteString("│ [y] Allow once   [n] Deny")
	if req.IsEdit {
		ui.WriteString("   [e] Accept edits in workspace")
	}
	if req.CommandPrefix != "" {
		fmt.Fprintf(&ui, "   [a] Allow prefix '%s:*'", req.CommandPrefix)
	}
	ui.WriteString("\r\n\x1b[1;33m╰───────────────────────────────────────────────────────────────╯\x1b[0m\r\n> ")
	_, _ = o.out.Write([]byte(ui.String()))
	o.mu.Unlock()

	action := tools.ApproveDeny
	reason := ""
	for {
		select {
		case <-ctx.Done():
			reason = "cancelled"
			goto done
		case ch := <-o.keyCh:
			switch ch {
			case 'y', 'Y', '\r', '\n':
				action = tools.ApproveOnce
				goto done
			case 'a', 'A':
				if req.CommandPrefix != "" {
					action = tools.ApprovePrefix
					goto done
				}
			case 'e', 'E':
				if req.IsEdit {
					action = tools.ApproveAcceptEdits
					goto done
				}
			case 'n', 'N', 0x1b, 0x03: // n, Esc, Ctrl+C
				action = tools.ApproveDeny
				goto done
			}
		}
	}

done:
	o.mu.Lock()
	o.prompting = false
	if !remoteAlt {
		_, _ = o.out.Write([]byte(exitAltScreen))
	}
	if o.pred != nil {
		if remoteAlt {
			// The prompt cleared the remote's screen: unknown until it repaints.
			o.pred.scr.forget()
		}
		o.write([]byte(o.pred.scr.pen.sgr()))
	}
	if o.buffered.Len() > 0 {
		if o.pred != nil {
			o.write(o.pred.server(o.buffered.Bytes()))
		} else {
			_, _ = o.out.Write(o.buffered.Bytes())
		}
		o.buffered.Reset()
	}
	o.mu.Unlock()
	if remoteAlt && o.requestBounce != nil {
		o.requestBounce()
	}
	return action, reason
}
