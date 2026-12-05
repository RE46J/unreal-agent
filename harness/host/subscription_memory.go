package host

import "sync/atomic"

// SubscriptionMemoryStats counts View subscriptions owned by one Host,
// including local consumers. Active counts registered live event channels,
// not handlers still draining an already closed channel. QueuePeak is the
// maximum observed depth of one channel, sampled immediately after each send
// (a concurrent receive may already have drained it) or at overflow (full).
// Gaps counts overflow evictions, whether or not the consumer reads the gap.
type SubscriptionMemoryStats struct {
	Active    int64  `json:"active"`
	QueuePeak int64  `json:"queue_peak"`
	Gaps      uint64 `json:"gaps"`
}

type subscriptionMemory struct {
	active, queuePeak atomic.Int64
	gaps              atomic.Uint64
}

func (m *subscriptionMemory) sampleQueue(n int) {
	for old := m.queuePeak.Load(); int64(n) > old; old = m.queuePeak.Load() {
		if m.queuePeak.CompareAndSwap(old, int64(n)) {
			return
		}
	}
}

// SubscriptionMemorySnapshot reads the Host's aggregate atomic counters
// without locking or traversing Sessions or subscriptions.
func (h *Host) SubscriptionMemorySnapshot() SubscriptionMemoryStats {
	m := &h.viewSubscriptions
	return SubscriptionMemoryStats{Active: m.active.Load(), QueuePeak: m.queuePeak.Load(), Gaps: m.gaps.Load()}
}

// closeSubscription unregisters a channel under Session.mu. The caller has
// already confirmed ownership, so cancel, overflow and stop count once.
func (s *Session) closeSubscription(id uint64, ch chan Event) {
	delete(s.subscribers, id)
	close(ch)
	if m := s.subscriptionMemory; m != nil {
		m.active.Add(-1)
	}
}
