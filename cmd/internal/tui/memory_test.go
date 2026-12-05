package tui

import (
	"encoding/json/v2"
	"io"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func TestTUIMemoryRunRegistersAndUnregistersConcurrentSnapshot(t *testing.T) {
	client := lazyFixture(historyPageItems + 5)
	keys := make(chan Key, 1)
	registered := make(chan func() MemorySnapshot, 2)
	done := make(chan error, 1)
	go func() {
		done <- Run(t.Context(), Config{Client: client, ID: "s", Keys: keys, Output: io.Discard,
			RegisterMemorySnapshot: func(snapshot func() MemorySnapshot) { registered <- snapshot },
			ViewerMemorySnapshot:   func() viewer.MemorySnapshot { return viewer.MemorySnapshot{Projections: 3} },
		})
	}()
	var snapshot func() MemorySnapshot
	select {
	case snapshot = <-registered:
	case err := <-done:
		t.Fatalf("Run exited without registering: %v", err)
	}
	if snapshot == nil {
		t.Fatal("Run registered nil at startup")
	}
	waitFor(t, func() bool {
		s := snapshot()
		return s.Root.ReadEntries == historyPageItems && s.Render.VisibleEntries > 0
	})
	keys <- Key{Name: "home"}
	waitFor(t, func() bool { return snapshot().Root.ReadEntries == historyPageItems+5 })
	s := snapshot()
	if s.Root.SliceCapacityBytes <= 0 || s.Render.VisibleEntries >= s.Root.ReadEntries || s.Render.VisibleConversationRows < s.Render.VisibleEntries || s.Render.BodyChipCardCapacityBytes <= 0 || s.Render.PaintedFrameBytes <= 0 || s.Viewer.Projections != 3 {
		t.Fatalf("wrong TUI gauges: %+v", s)
	}
	wire, err := json.Marshal(s)
	if err != nil || strings.Contains(string(wire), "entry-000") {
		t.Fatalf("diagnostic emitted transcript text or failed to marshal: %v", err)
	}
	keys <- Key{Name: "detach"}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case f := <-registered:
		if f != nil {
			t.Fatal("Run did not unregister on detach")
		}
	default:
		t.Fatal("Run did not call unregister")
	}
}

func TestTUIRenderMemoryVisibleEntriesAndCachePrune(t *testing.T) {
	s := Snapshot{Connected: true, Entries: []Entry{
		{Role: "you", Text: "first\nsecond"},
		{Role: "peer", PeerKind: "progress", Text: "folded"},
		{Role: "host", Text: "recorded"},
	}}
	u := UIState{cache: &bodyCache{measureMemory: true}, View: ViewChat, Theme: Theme{Plain: true}}
	var memory memoryState
	var r Renderer
	observe := func() RenderMemorySnapshot {
		f := RenderFrame(s, u, 80, 24)
		r.Draw(f)
		memory.measureRender(u, f, &r)
		return memory.snapshot().Render
	}
	first := observe()
	if first.VisibleEntries != 2 || first.VisibleConversationRows <= 2 || first.BodyEntries != 2 || first.BodyChipCardCapacityBytes <= 0 {
		t.Fatalf("canonical entries, fold, and row capacities: %+v", first)
	}
	s.Entries = nil
	next := observe()
	if next.VisibleEntries != 0 || next.BodyEntries != 0 || next.BodyChipCardCapacityBytes != 0 {
		t.Fatalf("pruned cache left capacity: %+v", next)
	}
	ranges := []scrollEntryRange{{start: 1, end: 5}, {start: 6, end: 8}, {id: scrollEntryID{ordinal: -1}, start: 9, end: 13}}
	if visibleEntries(ranges, 4, 7) != 2 || visibleEntries(ranges, 5, 6) != 0 || visibleEntries(ranges, 9, 13) != 0 {
		t.Fatal("visible count did not use half-open ranges or excluded draft")
	}
}
