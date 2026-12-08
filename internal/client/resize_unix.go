//go:build !windows

package client

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// watchResize calls onResize whenever the terminal reports a size change.
func watchResize(ctx context.Context, onResize func()) {
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, syscall.SIGWINCH)
	go func() {
		defer signal.Stop(ch)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
				onResize()
			}
		}
	}()
}
