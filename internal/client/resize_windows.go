//go:build windows

package client

import (
	"context"
	"time"
)

// watchResize calls onResize periodically: Windows consoles have no resize
// signal, and onResize only sends a frame when the size actually changed.
func watchResize(ctx context.Context, onResize func()) {
	go func() {
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				onResize()
			}
		}
	}()
}
