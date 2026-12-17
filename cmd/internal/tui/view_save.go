package tui

import (
	"context"
	"time"
)

// One writer prevents an earlier, slower save from undoing the newest view.
// Finishing a pending write on detach is bounded by the same gateway timeout.
func saveViewChoices(ctx context.Context, save func(context.Context, string) error, choices <-chan ViewMode, failures chan ViewMode) {
	for mode := range choices {
		saveCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := save(saveCtx, string(mode))
		cancel()
		if err != nil {
			select {
			case <-failures:
			default:
			}
			failures <- mode
		}
	}
}
