package tui

import (
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestHistoryPrependSurvivesLiveGrowthAndEnd(t *testing.T) {
	t.Parallel()
	const n = 6 * historyPageItems
	f := lazyFixture(n)
	m := NewModel("s")
	tail, err := f.InspectBefore(t.Context(), "s", 0, historyPageItems)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.seedTail(tail); err != nil {
		t.Fatal(err)
	}
	if err = m.LoadOlder(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	if len(m.historySpace) == 0 {
		t.Fatal("no room reserved for earlier pages")
	}
	// Fill and outgrow the tail while a user scrolls upwards.
	added := cap(m.state.Entries) - len(m.state.Entries) + 1
	live := lazyFixture(added).view
	for i := range live.History.Items {
		live.History.Items[i].Sequence += n
	}
	live.History.NextAfter = sessionstore.Sequence(n + added)
	if err = m.apply(live); err != nil {
		t.Fatal(err)
	}
	if m.historySpace != nil {
		t.Fatal("live append retained a stale backing array")
	}
	for m.state.OlderDropped {
		if err = m.LoadOlder(t.Context(), f); err != nil {
			t.Fatal(err)
		}
	}
	if len(m.state.Entries) != n+added || m.state.After != sessionstore.Sequence(n+added) {
		t.Fatal("lost live appends")
	}
	for i, e := range m.state.Entries {
		if e.Sequence != sessionstore.Sequence(i+1) {
			t.Fatalf("unexpected sequence at %d: %d", i, e.Sequence)
		}
	}
	m.ReturnToLatest(0)
	if m.historySpace != nil || len(m.state.Entries) != historyPageItems+added {
		t.Fatal("End lost live tail or retained preceding pages")
	}
}

func TestHistoryPrependDiscoversNestedCallsAcrossPages(t *testing.T) {
	t.Parallel()
	f := lazyFixture(2 * historyPageItems)
	call := func(id, parent string) llm.Item {
		return llm.Item{Type: llm.ItemToolCall, ParentCallID: parent, Data: llm.ToolCall{Name: "Read", CallID: id}}
	}
	f.view.History.Items[0].Data = sessionstore.ModelResponse{Response: llm.Response{Output: []llm.Item{call("child", "parent")}}}
	f.view.History.Items[historyPageItems].Data = sessionstore.ModelResponse{Response: llm.Response{Output: []llm.Item{call("parent", ""), call("child", "")}}}
	m := NewModel("s")
	tail, err := f.InspectBefore(t.Context(), "s", 0, historyPageItems)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.seedTail(tail); err != nil {
		t.Fatal(err)
	}
	before := m.Snapshot()
	if err = m.LoadOlder(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	got := m.state.Entries[historyPageItems-1].Calls
	if len(before.Entries[0].Calls) != 2 || len(got) != 1 || got[0].CallID != "parent" || got[0].NestedTools != 1 {
		t.Fatalf("old page failed to reconcile nested calls: %+v", got)
	}
}

func TestHistoryStalledPageLeavesCursorUntouched(t *testing.T) {
	t.Parallel()
	f := lazyFixture(2 * historyPageItems)
	tail, err := f.InspectBefore(t.Context(), "s", 0, historyPageItems)
	if err != nil {
		t.Fatal(err)
	}
	m := NewModel("s")
	if err = m.seedTail(tail); err != nil {
		t.Fatal(err)
	}
	before := m.state
	stale := tail
	stale.Generation = "other"
	stale.History.Items = f.view.History.Items[:historyPageItems]
	for _, bad := range []host.View{{History: host.HistoryPage{Older: true}}, tail, stale} {
		r := &operationPageClient{fakeClient: newFake(), before: bad}
		if err = m.LoadOlder(t.Context(), r); err == nil {
			t.Fatal("stalled or stale page accepted")
		}
		if m.state.HistoryFirst != before.HistoryFirst || m.state.Version != before.Version || !m.state.OlderDropped {
			t.Fatal("incomplete page modified the live boundary")
		}
	}
	if err = m.LoadOlder(t.Context(), f); err != nil || m.state.OlderDropped {
		t.Fatal("could not retry after a stalled page", err)
	}
}
