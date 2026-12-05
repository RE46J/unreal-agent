package host

import "testing"

func TestSubscriptionMemoryCountsLocalQueuesAndOverflow(t *testing.T) {
	h := new(Host)
	owner := func() *Session {
		return &Session{running: true, subscribers: make(map[uint64]chan Event), subscriptionMemory: &h.viewSubscriptions}
	}
	a, b := owner(), owner()
	subscribe := func(s *Session, capacity int) Subscription {
		t.Helper()
		sub, err := s.Subscribe(0, 1, capacity)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sub.Cancel)
		return sub
	}
	slow, cancel := subscribe(a, 2), subscribe(b, 10)
	check := func(active, peak int64, gaps uint64) {
		t.Helper()
		want := SubscriptionMemoryStats{Active: active, QueuePeak: peak, Gaps: gaps}
		if got := h.SubscriptionMemorySnapshot(); got != want {
			t.Fatalf("subscription metrics = %+v, want %+v", got, want)
		}
	}
	broadcast := func(s *Session, kind string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.broadcast(Event{Kind: kind})
	}
	check(2, 0, 0)
	broadcast(a, "item")
	check(2, 1, 0)
	broadcast(a, "item")
	check(2, 2, 0)
	<-slow.Events
	// Peak is sampled between sends, not a live aggregate queue length.
	check(2, 2, 0)
	broadcast(a, "item")
	broadcast(a, "item")
	check(1, 2, 1)
	if event := <-slow.Events; event.Kind != "gap" {
		t.Fatalf("overflow sent %q, want gap", event.Kind)
	}
	if _, open := <-slow.Events; open {
		t.Fatal("overflow did not close subscription")
	}
	slow.Cancel()
	check(1, 2, 1)
	cancel.Cancel()
	cancel.Cancel()
	check(0, 2, 1)
	b.running = false
	closed := subscribe(b, 1)
	if _, open := <-closed.Events; open {
		t.Fatal("stopped Session should not register a subscription")
	}
	check(0, 2, 1)
}

func TestSubscriptionMemoryClearsOnOwnerStop(t *testing.T) {
	h := newTestHost(t, t.TempDir())
	s, err := h.Create(t.Context(), Options{ID: "synthetic-stop"})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := s.Subscribe(0, 1, 128)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sub.Cancel)
	if got := h.SubscriptionMemorySnapshot(); got.Active != 1 {
		t.Fatalf("registered subscription = %+v", got)
	}
	stop(t, s)
	if got := h.SubscriptionMemorySnapshot(); got.Active != 0 || got.Gaps != 0 {
		t.Fatalf("owner stop should unregister without a gap: %+v", got)
	}
	var stopped bool
	for event := range sub.Events {
		stopped = stopped || event.Kind == "stopped"
	}
	if !stopped {
		t.Fatal("subscriber did not receive stop event")
	}
}
