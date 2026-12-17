package host

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

func TestObservationExternalInputOwnsAbbreviatedPayload(t *testing.T) {
	in := input("u", strings.Repeat("日本語 \t 👨‍👩‍👧‍👦 ", 200))
	in.Deferred = true
	original := string(in.Payload)
	source := sessionstore.Item{Sequence: 1, Kind: sessionstore.ItemInput, Data: in}
	got := observationItem(source)
	shown := got.Data.(inbox.Input)
	if shown.ID != in.ID || shown.Kind != in.Kind || !shown.Deferred || len(shown.Payload) == 0 || len(shown.Payload) >= len(in.Payload) {
		t.Fatal("lost input metadata or abbreviated text")
	}
	// The old path round-tripped this value through the gateway codec.
	if !reflect.DeepEqual(got, clone(got)) {
		t.Fatal("shortened input changed in transport")
	}
	shown.Payload[0] = '!'
	if string(in.Payload) != original || observationItem(source).Data.(inbox.Input).Payload[0] == '!' {
		t.Fatal("viewer mutation reached another observation or canonical input")
	}
}

func TestObservationReattachUsesOnlyStableProjection(t *testing.T) {
	ctx := t.Context()
	store, err := localfile.New(t.TempDir())
	mustHistory(t, err)
	const id session.ID = "observation-cache"
	lease, err := store.AcquireWriter(id)
	mustHistory(t, err)
	defer lease.Close()
	snapshot, err := store.Create(ctx, id)
	mustHistory(t, err)
	s := &Session{ID: id, store: store, snapshot: snapshot, Generation: "g", revision: 1, running: true, memoryOwner: &sessionMemory{}}
	store.AddObserver(func(_ session.ID, item sessionstore.Item) { s.rememberItem(item, true) })
	const count = observationPageSize + 2
	op := operation.Operation{ID: "op", Type: "fixture", Version: 1, ToolName: "Fixture", Status: operation.StatusAwaiting, State: []byte(`{"step":1}`)}
	mustHistory(t, appendHistoryIntent(ctx, store, id, "intent", op))
	w := &serializedStore{s}
	mustHistory(t, w.SaveOperation(ctx, id, op))
	text := strings.Repeat("body ", 200)
	for i := 2; i <= count; i++ {
		mustHistory(t, w.AppendInput(ctx, id, input(fmt.Sprint(i), text)))
	}
	read := func(recent int) []View {
		t.Helper()
		var pages []View
		mustHistory(t, s.ObservePages(ctx, recent, func(v View) error { pages = append(pages, v); return nil }))
		if len(pages) != 2 || pages[1].History.NextAfter != s.lastItem {
			t.Fatal("changed observation boundary")
		}
		return pages
	}
	err = s.ObservePages(ctx, 1, func(v View) error { return context.Canceled })
	if !errors.Is(err, context.Canceled) || len(s.observationCache.pages) != 0 {
		t.Fatal("published interrupted observation", err)
	}
	first := read(1)
	if len(s.observationCache.pages) != 1 || s.observationCache.bytes <= 0 || s.memoryPublished.ObservationBytes != int64(s.observationCache.bytes) {
		t.Fatal("missing abbreviated prefix")
	}
	if len(first[0].Operations) != 1 || len(first[0].History.Items[1].Data.(inbox.Input).Payload) > 500 {
		t.Fatal("bad fixture")
	}
	first[0].History.Items[1].Data.(inbox.Input).Payload[0] = '!'
	first[0].Operations[0].State[0] = '!'
	op.Status, op.State = operation.StatusCompleted, []byte(`{"step":2}`)
	mustHistory(t, w.SaveOperation(ctx, id, op))
	mustHistory(t, w.AppendInput(ctx, id, input("late", text)))
	second := read(1)
	if len(second[0].Operations) != 1 || !reflect.DeepEqual(second[0].Operations[0], op) || second[0].Revision <= first[0].Revision {
		t.Fatal("reuse lost latest operation checkpoint", second[0].Operations)
	}
	if second[0].History.Items[1].Data.(inbox.Input).Payload[0] == '!' || len(second[1].History.Items) != 3 || len(second[1].History.Items[2].Data.(inbox.Input).Payload) < 500 {
		t.Fatal("replayed mutable data or lost full recent text")
	}
	// A caller may ask for a larger recent window after another caller seeded the cache.
	if len(read(count + 1)[0].History.Items[1].Data.(inbox.Input).Payload) < 500 {
		t.Fatal("abbreviated a requested full body")
	}
	old := s.observationSnapshot()
	s.Generation = "new"
	s.publishObservation(old)
	if got := s.observationSnapshot(); len(got.pages) != 0 {
		t.Fatal("reused prior generation")
	}
	fresh := read(1)
	if !reflect.DeepEqual(second[0].History, fresh[0].History) {
		t.Fatal("cache and canonical fallback disagree")
	}
	s.observationCache.pages[0] = []byte("bad")
	if !reflect.DeepEqual(second[0].History, read(1)[0].History) {
		t.Fatal("failed to fall back after unreadable cache")
	}
	s.running = false
	if got := s.observationSnapshot(); len(got.pages) != 0 || got.generation != "" {
		t.Fatal("stopped session reused live metadata")
	}
}
