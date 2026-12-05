package tui

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func TestReturnToLatestReleasesOffscreenPagesAndReloads(t *testing.T) {
	t.Parallel()
	const n = 3 * historyPageItems
	r := lazyFixture(n)
	m := NewModel("s")
	tail, err := r.InspectBefore(t.Context(), "s", 0, historyPageItems)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.seedTail(tail); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := m.LoadOlder(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	all := m.Snapshot()
	u := UIState{View: ViewSplit, Now: time.Unix(1000, 0), Theme: Theme{Plain: true}, cache: &bodyCache{measureMemory: true}, Viewer: viewer.PanelSnapshot{Version: 1}}
	before := RenderFrame(all, u, 160, 32)
	if len(all.Entries) != n || u.cache.work == nil || len(u.cache.conversation.rows) < n || len(u.cache.entries) != n {
		t.Fatal("fixture did not populate history, body, and work-card caches")
	}
	if len(u.cache.work.source.Entries) != 0 {
		t.Fatal("card index retained a second reference to conversation entries")
	}
	visible := u.cache.latestVisibleSequence(before.ConversationHeight)
	if visible <= 2*historyPageItems || visible >= n {
		t.Fatalf("latest range does not point into attach tail: %d", visible)
	}
	oldEntries, oldPages := m.state.Entries, m.historyPages
	m.ReturnToLatest(visible)
	u.cache.releaseConversation()
	if len(u.cache.conversation.rows) != 0 || u.cache.entries != nil || u.cache.chips != nil || u.cache.index != nil || u.cache.work != nil || u.cache.rendered.valid {
		t.Fatal("old history remains reachable from render caches")
	}
	s := m.Snapshot()
	if s.After != all.After || s.Revision != all.Revision || !s.OlderDropped || s.HistoryFirst != 2*historyPageItems+1 || len(s.Entries) != historyPageItems {
		t.Fatalf("bad tail boundary: after=%d first=%d entries=%d older=%t", s.After, s.HistoryFirst, len(s.Entries), s.OlderDropped)
	}
	if &m.state.Entries[0] == &oldEntries[2*historyPageItems] || &m.historyPages[0] == &oldPages[0] {
		t.Fatal("a subslice still holds the old entry or boundary backing")
	}
	got := cachedFrameOracle(t, s, u, 160, 32)
	if got.ConversationRows >= before.ConversationRows || !reflect.DeepEqual(got.Lines, before.Lines) {
		t.Fatal("End failed to reduce cached rows or changed the visible tail")
	}
	t.Logf("retained entries %d → %d, conversation rows %d → %d; painted viewport unchanged", len(all.Entries), len(s.Entries), before.ConversationRows, got.ConversationRows)
	for s.OlderDropped {
		if err := m.LoadOlder(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		s = m.Snapshot()
	}
	if r.backwards != 5 || r.backwardItems != 5*historyPageItems || !reflect.DeepEqual(s.Entries, all.Entries) {
		t.Fatalf("wrong canonical reread: %d requests, %d items", r.backwards, r.backwardItems)
	}
}

func TestReturnToLatestKeepsVisiblePreviousPageAndBackgroundPrefix(t *testing.T) {
	t.Parallel()
	const n = 3 * historyPageItems
	r := lazyFixture(n)
	for i := range r.view.History.Items {
		if i != historyPageItems+4 && i != n-1 {
			r.view.History.Items[i].Data = session.Turn{}
		}
	}
	// The main agent's own tool run folds into the run that the older page's
	// prefix began.
	r.view.History.Items[historyPageItems+4].Data = sessionstore.ModelResponse{Response: llm.Response{Output: []llm.Item{{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "read", Name: "Read"}}}}}
	tail, err := r.InspectBefore(t.Context(), "s", 0, historyPageItems)
	if err != nil {
		t.Fatal(err)
	}
	older, err := r.InspectBefore(t.Context(), "s", tail.History.Items[0].Sequence, historyPageItems)
	if err != nil {
		t.Fatal(err)
	}
	older.History.WorkPrefix = &host.HistoryWork{Entries: 1, Tools: 2, Through: historyPageItems - 1, Turns: []session.TurnID{"old-turn"}}
	olderReader := &operationPageClient{fakeClient: newFake(), before: older}
	m := NewModel("s")
	if err := m.seedTail(tail); err != nil {
		t.Fatal(err)
	}
	if err := m.LoadOlder(t.Context(), olderReader); err != nil {
		t.Fatal(err)
	}
	if err := m.LoadOlder(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	// For the end viewport a folded row, like an ordinary body row, can be
	// the portion of a predecessor page still in view.
	s := m.Snapshot()
	c := &bodyCache{}
	u := UIState{cache: c, Theme: Theme{Plain: true}}
	s.HistoryWorkPrefix = older.History.WorkPrefix
	s.Entries[len(s.Entries)-1].Role = "you"
	l := makeLayout(80, 30)
	rows := c.conversationRows(s, u, l)
	room := len(rows) - 2 // Exclude the leading history marker and gap.
	visible := c.latestVisibleSequence(room)
	if visible != historyPageItems+5 {
		t.Fatalf("fold lost its page boundary: %d", visible)
	}
	m.ReturnToLatest(visible)
	s = m.Snapshot()
	if s.HistoryFirst != historyPageItems+1 || !s.OlderDropped || !reflect.DeepEqual(s.HistoryWorkPrefix, older.History.WorkPrefix) || len(s.Entries) != 2 {
		t.Fatalf("lost visible older page or its prefix: first=%d older=%t entries=%d prefix=%+v", s.HistoryFirst, s.OlderDropped, len(s.Entries), s.HistoryWorkPrefix)
	}
	s.Entries[len(s.Entries)-1].Role = "you"
	if got := chatText(s, u, 80); !strings.Contains(got, "裏の作業  1ターン · ツール3回") {
		t.Fatalf("fold no longer represents prior work: %s", got)
	}
}

func TestReturnToLatestKeepsCurrentOperationsAndReloadsLateReceipt(t *testing.T) {
	t.Parallel()
	at := time.Unix(1000, 0)
	oldCall := operationReceiptItem(1, at)
	liveCall := operationReceiptItem(4, at)
	response := liveCall.Data.(sessionstore.ModelResponse)
	response.Response.Output[0] = llm.Item{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "child-start", Name: "SubagentStart"}}
	liveCall.Data = response
	old := operation.Operation{ID: "old", ToolName: "Bash", Status: operation.StatusFailed, State: []byte(`{"TerminalError":"late old failure"}`)}
	active := operation.Operation{ID: "active", ToolName: "Read", Status: operation.StatusReady}
	child := operation.Operation{ID: "child-start-op", ToolName: "SubagentStart", Status: operation.StatusCompleted}
	direct := operation.Operation{ID: "direct", ToolName: "Read", Status: operation.StatusCompleted}
	status := func(seq sessionstore.Sequence, callID string, op operation.Operation) host.HistoryItem {
		item := operationReceiptStatus(seq, at.Add(time.Second), op)
		d := item.Data.(sessionstore.ToolCallStatus)
		d.CallID = callID
		item.Data = d
		return item
	}
	olderStatus := status(2, "call", old)
	reader := &operationPageClient{fakeClient: newFake(), before: host.View{
		Generation: "g", Revision: 10, Operations: []operation.Operation{old, active},
		History:         host.HistoryPage{Items: []host.HistoryItem{oldCall, olderStatus}, NextAfter: 2},
		HistoryReceipts: []host.HistoryReceipt{{Status: olderStatus.Data.(sessionstore.ToolCallStatus), At: at.Add(3 * time.Second), StartedAt: at}},
	}}
	m := NewModel("s")
	if err := m.seedTail(host.View{Generation: "g", Revision: 6, Running: true, Operations: []operation.Operation{active, child, direct}, History: host.HistoryPage{
		Items: []host.HistoryItem{status(3, "not-a-displayed-call", direct), liveCall, status(5, "child-start", child)}, NextAfter: 5, Older: true,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := m.LoadOlder(t.Context(), reader); err != nil {
		t.Fatal(err)
	}
	m.ReturnToLatest(0)
	s := m.Snapshot()
	ids := make([]operation.ID, 0, len(s.Operations))
	for _, op := range s.Operations {
		ids = append(ids, op.ID)
	}
	if !slices.Equal(ids, []operation.ID{active.ID, child.ID, direct.ID}) || s.operationReasons[old.ID] != "" || !mainBusy(s) {
		t.Fatalf("prune missed an old operation or dropped a live/in-tail checkpoint: %+v", s.Operations)
	}
	if _, ok := m.operationPositions[old.ID]; ok {
		t.Fatal("discarded checkpoint still has a position")
	}
	t.Logf("retained checkpoints 4 → %d (in-flight, spawn receipt, direct tail reference)", len(s.Operations))
	got, _ := currentReceipt(s.Entries[0].Calls[0], s, UIState{Now: at})
	if got.Status != operation.StatusCompleted || !slices.Equal(got.Operations, []operation.ID{child.ID}) {
		t.Fatalf("lost terminal spawn receipt: %+v", got)
	}
	if err := m.LoadOlder(t.Context(), reader); err != nil {
		t.Fatal(err)
	}
	s = m.Snapshot()
	got, elapsed := currentReceipt(s.Entries[0].Calls[0], s, UIState{Now: at})
	if got.Status != operation.StatusFailed || got.Reason != "late old failure" || !elapsed.Known || elapsed.Value != 3*time.Second {
		t.Fatalf("reread lost late receipt and elapsed time: %+v %+v", got, elapsed)
	}
}

func TestReturnToLatestInvalidatesOldHistoryEpoch(t *testing.T) {
	t.Parallel()
	r := lazyFixture(2 * historyPageItems)
	m := NewModel("s")
	tail, err := r.InspectBefore(t.Context(), "s", 0, historyPageItems)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.seedTail(tail); err != nil {
		t.Fatal(err)
	}
	epoch := m.HistoryEpoch()
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	r.gate, r.entered = gate, entered
	done := make(chan error, 1)
	go func() { done <- m.loadOlder(t.Context(), r, epoch) }()
	<-entered
	m.ReturnToLatest(0)
	close(gate)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("old request applied or lost its epoch: %v", err)
	}
	if err := m.loadOlder(t.Context(), r, epoch); !errors.Is(err, context.Canceled) {
		t.Fatalf("stale Home loop could start a new request: %v", err)
	}
	if s := m.Snapshot(); s.HistoryFirst != historyPageItems+1 || len(s.Entries) != historyPageItems || r.backwards != 2 {
		t.Fatalf("stale request changed tail or reread: first=%d entries=%d reads=%d", s.HistoryFirst, len(s.Entries), r.backwards)
	}
}
