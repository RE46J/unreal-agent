package coordinator

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// Only consecutive transient inference errors on this executor's applied
// runtime participate. No other session, provider or tool is delayed.
type inferenceBackoff struct {
	revision uint64
	failures int
}

func (b *inferenceBackoff) next(revision uint64) time.Duration {
	if b.revision != revision {
		*b = inferenceBackoff{revision: revision}
	}
	b.failures = min(b.failures+1, 5)
	// Keep the existing quick retry. Spread subsequent retries across the
	// second half of the window to avoid synchronized bursts after an outage.
	if b.failures == 1 {
		return 2 * time.Second
	}
	window := time.Second << b.failures
	return window/2 + rand.N(window/2)
}

// Only count quiescence with live child work and no competing blocker.
// This evidence never grants an extra admission slot or restarts a child.
func (c *coordinator) observeChildWait(ctx context.Context) {
	record := c.dependencies.RecordActivity
	if record == nil {
		return
	}
	waiting := false
	if c.cancelModel == nil && c.modelRetry == nil && !c.state.callModel && !c.held() && c.failedModel == nil &&
		c.stop.request.Mode == "" && c.wakingInputs() == 0 && len(c.completedChildren) == 0 && len(c.state.toolCalls) == 0 &&
		c.replyRunningID == "" {
		for _, op := range c.state.operations {
			if operationIsTerminal(op.Status) {
				continue
			}
			if !isChildStart(op) {
				waiting = false
				break
			}
			waiting = true
		}
	}
	if c.waitingOnChildren == waiting {
		return
	}
	c.waitingOnChildren = waiting
	kind := "child_wait_begin"
	if !waiting {
		kind = "child_wait_end"
	}
	if err := record(ctx, llm.ActivityRecord{Kind: kind, StartedAt: c.now().UTC()}); err != nil {
		slog.Warn("record child wait", "error", err)
	}
}
