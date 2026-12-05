//go:build unix

package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// watchHeapProfileSignal handles diagnostics in an ordinary goroutine without
// touching the terminal or other process output.
func watchHeapProfileSignal(ctx context.Context) {
	d := getHeapProfileDiagnostics(ctx)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR1)
	go func() {
		defer signal.Stop(signals)
		for {
			select {
			case <-ctx.Done():
				return
			case <-signals:
				received := time.Now()
				_ = d.write(os.TempDir(), received)
			}
		}
	}()
}
