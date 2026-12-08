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
	_, _ = o.out.Write(data)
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
	if o.buffered.Len() > 0 {
		_, _ = o.out.Write(o.buffered.Bytes())
		o.buffered.Reset()
	}
	o.mu.Unlock()
	if remoteAlt && o.requestBounce != nil {
		o.requestBounce()
	}
	return action, reason
}
