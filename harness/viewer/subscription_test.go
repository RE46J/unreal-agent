package viewer

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

func TestDescendantSubscriptionSharedAndIncremental(t *testing.T) {
	f := ownershipFixture(t)
	_, err := f.child.Stop(t.Context(), f.child.Generation, inbox.StopHard, "freeze fixture")
	must(t, err)
	must(t, f.child.Wait(t.Context()))
	store, err := localfile.New(f.dir)
	must(t, err)
	path := filepath.Join(f.dir, string(f.child.ID)+".session.jsonl")
	original, err := os.ReadFile(path)
	must(t, err)
	readers := [2]ParentReader{{Host: f.host, ParentID: f.parent.ID}, {Host: f.host, ParentID: f.parent.ID}}
	type result struct {
		v host.ObservationVersion
		u llm.SubscriptionObservations
		e error
	}
	watch := func(ctx context.Context, r ParentReader, after host.ObservationVersion) <-chan result {
		ch := make(chan result, 1)
		go func() {
			v, value, err := r.watchSubscription(ctx, after)
			ch <- result{v, value, err}
		}()
		return ch
	}
	pair := func(ctx context.Context, after host.ObservationVersion) [2]<-chan result {
		return [2]<-chan result{watch(ctx, readers[0], after), watch(ctx, readers[1], after)}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	first := pair(ctx, host.ObservationVersion{})
	a, b := <-first[0], <-first[1]
	must(t, a.e)
	must(t, b.e)
	if a.v != b.v || a.v.Revision == 0 || len(a.u) != 0 || len(b.u) != 0 {
		t.Fatalf("unshared initial observation: %+v %+v", a, b)
	}
	cold := f.host.MemorySnapshot().ChildReadCache
	if cold.Subscription.Entries != 1 || cold.Subscription.Misses != 1 || cold.OperationReinterpreted != 1 {
		t.Fatalf("expected one root projection across both viewers: %+v", cold)
	}

	// Both readers keep waiting across an unchanged Host tick. That tick
	// must be a metadata hit with no extra bytes read or Operation decoding.
	pending := pair(ctx, a.v)
	deadline := time.NewTimer(1500 * time.Millisecond)
	tick := time.NewTicker(5 * time.Millisecond)
	defer deadline.Stop()
	defer tick.Stop()
	var warm host.ChildReadCacheMemorySnapshot
	for warm.Subscription.Hits == cold.Subscription.Hits || warm.Subscription.Hits == 0 {
		select {
		case <-deadline.C:
			t.Fatal("no unchanged host scan")
		case got := <-pending[0]:
			t.Fatalf("sent unchanged value: %+v", got)
		case <-tick.C:
			warm = f.host.MemorySnapshot().ChildReadCache
		}
	}
	if warm.Subscription.ReadBytes != cold.Subscription.ReadBytes || warm.OperationReinterpreted != cold.OperationReinterpreted {
		t.Fatalf("unchanged poll re-read / reinterpreted: cold=%+v warm=%+v", cold, warm)
	}
	appendedAt := time.Now()
	must(t, store.AppendHostRecord(ctx, f.child.ID, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity,
		Activity: &llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude",
			Subscription: []llm.SubscriptionUsage{{Window: "seven_day", UsedPercent: new(23.0)}}}}))
	var received host.ObservationVersion
	for i, result := range pending {
		select {
		case got := <-result:
			must(t, got.e)
			if got.v.Revision != a.v.Revision+1 || len(got.u) != 1 || got.u[0].UsedPercent == nil || *got.u[0].UsedPercent != 23 {
				t.Fatalf("watcher %d did not receive the new value: %+v", i, got)
			}
			received = got.v
		case <-time.After(1300 * time.Millisecond):
			t.Fatalf("watcher %d did not receive the new value within one scan", i)
		}
	}
	delay := time.Since(appendedAt)
	info, err := os.Stat(path)
	must(t, err)
	afterAppend := f.host.MemorySnapshot().ChildReadCache
	if got, want := afterAppend.Subscription.ReadBytes-warm.Subscription.ReadBytes, uint64(info.Size()-int64(len(original))); got != want || afterAppend.OperationReinterpreted != warm.OperationReinterpreted {
		t.Fatalf("append: bytes=%d want=%d, reinterpreted=%d", got, want, afterAppend.OperationReinterpreted-warm.OperationReinterpreted)
	}
	// A corrupt verified child must stop contributing, not preserve a stale
	// previous value indefinitely; errors in the overall request are distinct.
	invalid := []byte("invalid canonical record\n")
	must(t, os.WriteFile(path, invalid, 0o600))
	got := <-watch(ctx, readers[0], received)
	must(t, got.e)
	if len(got.u) != 0 || got.v.Revision != received.Revision+1 {
		t.Fatalf("did not clear unreadable branch: %+v", got)
	}
	failed := f.host.MemorySnapshot().ChildReadCache
	if failed.Subscription.ReadBytes-afterAppend.Subscription.ReadBytes != uint64(len(invalid)) {
		t.Fatalf("bad replacement read: %+v", failed)
	}
	t.Logf("cold %d B, unchanged +0 B/+0 decoded, append +%d B/+0 decoded, both viewers updated after %v, malformed +%d B",
		cold.Subscription.ReadBytes, afterAppend.Subscription.ReadBytes-warm.Subscription.ReadBytes, delay, len(invalid))
}

func TestDescendantSubscriptionNodeSelectionAndFork(t *testing.T) {
	n := &subscriptionNode{id: "child"}
	at := time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)
	config := func(provider string) sessionstore.Item {
		return sessionstore.Item{Data: sessionstore.HostRecord{Kind: "configuration", Configuration: []byte(`{"Provider":{"provider":"` + provider + `","model":{"id":"sample"}}}`)}}
	}
	response := func() sessionstore.Item {
		return sessionstore.Item{RecordedAt: at, Data: sessionstore.ModelResponse{Response: llm.Response{Stop: llm.StopComplete}}}
	}
	applied := func(provider string) sessionstore.Item {
		return sessionstore.Item{Data: sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostRuntimeApplied,
			Selection: &sessionstore.RuntimeSelection{Version: 1, Revision: 1, RequestID: "apply", Provider: provider, Model: "sample", Binding: `{"backend":"recorded"}`}}}
	}
	n.observe(sessionstore.Item{Data: sessionstore.HostRecord{Kind: "configuration", Configuration: []byte(`{"Provider":{"provider":"openai-codex"}}`)}})
	n.observe(config("claude"))
	n.observe(config("openai-codex")) // the first effective configuration wins
	n.observe(response())
	if len(n.latest) != 1 || n.latest[0].Provider != "claude" || n.latest[0].Window != "" {
		t.Fatalf("provider fallback lost successful Claude response: %+v", n.latest)
	}
	old := n.latest.Clone()
	at = at.Add(time.Minute)
	n.observe(applied("openai-codex"))
	n.observe(config("claude")) // a configuration cannot overwrite an applied runtime
	n.observe(response())
	if !reflect.DeepEqual(n.latest, old) || n.provider != "openai-codex" {
		t.Fatalf("runtime activation did not supersede creation config: %+v", n)
	}
	n.lineage = subscriptionLineage{"parent", "handle"}
	n.observe(sessionstore.Item{Kind: sessionstore.ItemFork})
	if !reflect.DeepEqual(n.latest, old) || n.provider != "" || n.lineage != (subscriptionLineage{}) {
		t.Fatalf("fork cleared observations or retained lineage/provider: %+v", n)
	}
	n.observe(response())
	if !reflect.DeepEqual(n.latest, old) {
		t.Fatalf("provider fallback used pre-fork selection: %+v", n.latest)
	}
	n.observe(applied("claude"))
	n.observe(config("openai-codex")) // an applied runtime may precede the first config after a fork
	n.observe(response())
	if !n.latest[0].ObservedAt.Equal(at) {
		t.Fatalf("runtime activation did not supply provider: %+v", n.latest)
	}
}
