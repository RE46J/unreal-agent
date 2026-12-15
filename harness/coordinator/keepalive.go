package coordinator

import (
	"context"
	"log/slog"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

const (
	// A provider's prompt cache is reused for about an hour. Ring well before
	// that, and give up on a ring that came too late to help.
	defaultKeepAliveAfter  = 55 * time.Minute
	defaultKeepAliveLatest = 58 * time.Minute
)

func (current *coordinator) keepAliveAfter() time.Duration {
	if after := current.dependencies.KeepAliveAfter; after > 0 {
		return after
	}
	return defaultKeepAliveAfter
}

func (current *coordinator) keepAliveLatest() time.Duration {
	if latest := current.dependencies.KeepAliveLatest; latest > 0 {
		return latest
	}
	return defaultKeepAliveLatest
}

func (current *coordinator) now() time.Time {
	if now := current.dependencies.Now; now != nil {
		return now()
	}
	return time.Now()
}

// noteModelCallEnd records when a model call, real or keep-alive, returned and
// lets the next delay be measured from it. The wall clock is stripped of its
// monotonic reading so a substituted Now can stand in for it.
func (current *coordinator) noteModelCallEnd() {
	current.lastModelCallEnd = current.now().Round(0)
	current.keepAliveRungAt = time.Time{}
	current.keepAliveExpired = false
	// A call has been made, so the retained request is real: keep-alive may
	// repeat it, and a failed turn leaves the cache just as warm.
	current.idlePending = true
}

// keepAliveDeadline is the last call's end plus the keep-alive delay.
func (current *coordinator) keepAliveDeadline() time.Time {
	return current.lastModelCallEnd.Add(current.keepAliveAfter())
}

// keepAliveBlocker returns an empty reason only while the clock should run.
// Reasons are fixed labels, never the prompt, a command or a conversation ID.
func (current *coordinator) keepAliveBlocker() string {
	if current.keepAliveExpired {
		return "past_latest"
	}
	if _, ok := current.dependencies.LLM.(llm.IdleAdapter); !ok {
		return "no_idle_adapter"
	}
	if current.cancelModel != nil || current.modelRetry != nil || current.state.callModel {
		return "model_busy"
	}
	if !current.idlePending {
		return "no_request"
	}
	if current.cancelIdle != nil {
		return "maintenance_running"
	}
	if current.wakingInputs() != 0 || len(current.completedChildren) != 0 {
		return "input_pending"
	}
	if len(current.state.toolCalls) != 0 {
		return "tool_pending"
	}
	if current.held() || current.stop.request.Mode != "" {
		return "stopped"
	}
	runningChild := false
	for _, op := range current.state.operations {
		if operationIsTerminal(op.Status) {
			continue
		}
		if !isChildStart(op) {
			return "operation_pending"
		}
		runningChild = true
	}
	if !runningChild && current.undeliveredAcceptedNotices() == 0 {
		return "no_child_or_notice"
	}
	return ""
}

// keepAliveAlreadyRung reports a ring for the current deadline. Nothing rearms
// until another call ends, so one deadline rings at most once.
func (current *coordinator) keepAliveAlreadyRung() bool {
	return !current.keepAliveRungAt.IsZero() && current.keepAliveRungAt.Equal(current.keepAliveDeadline())
}

// time.After waits on the monotonic clock. On WSL a single 55-minute wait
// can take over 58 wall minutes. Recheck the absolute deadline even if no
// other events reach the parent; only a due timer wakes the Session.
func (current *coordinator) keepAliveTimer() <-chan time.Time {
	remaining := current.keepAliveDeadline().Sub(current.now())
	return time.After(min(remaining, time.Minute))
}

func (current *coordinator) logKeepAliveSkip(reason string, now time.Time) {
	slog.Info("cache keep-alive skipped", "session", current.dependencies.SessionID,
		"turn", current.idleOptions.Identity.TurnID, "reason", reason, "elapsed", now.Sub(current.lastModelCallEnd))
}

// ringKeepAlive runs on the coordinator goroutine with the same state that
// armed the timer. A late ring gives up until the next call ends.
func (current *coordinator) ringKeepAlive(ctx context.Context, now time.Time) {
	// One deadline rings once: the latch clears when another call ends.
	current.keepAliveRungAt = current.keepAliveDeadline()
	if now.Sub(current.lastModelCallEnd) > current.keepAliveLatest() {
		current.keepAliveExpired = true
		current.logKeepAliveSkip("past_latest", now)
		return
	}
	if current.undeliveredAcceptedNotices() > 0 {
		current.logKeepAliveSkip("deliver_accepted_notice", now)
		current.state.callModel = true
		return
	}
	current.startIdle(ctx)
}

// undeliveredAcceptedNotices counts a harness-accepted child's ended notices
// that no model request has carried yet.
func (current *coordinator) undeliveredAcceptedNotices() int {
	accepted := current.state.quietAccepted
	if failed := current.failedModel; failed != nil {
		accepted -= failed.quietAccepted
	}
	return max(accepted, 0)
}
