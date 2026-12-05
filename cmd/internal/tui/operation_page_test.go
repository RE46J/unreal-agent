package tui

import (
	"context"
	"io/fs"
	"reflect"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

type operationPageClient struct {
	*fakeClient
	latest    map[operation.ID]operation.Operation
	reads     []operation.ID
	before    host.View
	onInspect func()
}

func (r *operationPageClient) Operation(_ context.Context, _ session.ID, oid operation.ID) (operation.Operation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads = append(r.reads, oid)
	if op, ok := r.latest[oid]; ok {
		return op, nil
	}
	return operation.Operation{}, fs.ErrNotExist
}

func (r *operationPageClient) InspectBefore(context.Context, session.ID, sessionstore.Sequence, int) (host.View, error) {
	return r.before, nil
}

func (r *operationPageClient) Inspect(ctx context.Context, id session.ID, after sessionstore.Sequence, limit int) (host.View, error) {
	v, err := r.fakeClient.Inspect(ctx, id, after, limit)
	if r.onInspect != nil {
		fn := r.onInspect
		r.onInspect = nil
		fn()
	}
	return v, err
}

func operationReceiptItem(seq sessionstore.Sequence, at time.Time) host.HistoryItem {
	call := llm.ToolCall{CallID: "call", Name: "Bash", Arguments: `{"command":"pwd"}`}
	return host.HistoryItem{Sequence: seq, RecordedAt: at, Kind: sessionstore.ItemModelResponse, Data: sessionstore.ModelResponse{TurnID: "turn", Response: llm.Response{Output: []llm.Item{{Type: llm.ItemToolCall, Data: call}}}}}
}

func operationReceiptStatus(seq sessionstore.Sequence, at time.Time, op operation.Operation) host.HistoryItem {
	return host.HistoryItem{Sequence: seq, RecordedAt: at, Kind: sessionstore.ItemToolCallStatus, Data: sessionstore.ToolCallStatus{TurnID: "turn", CallID: "call", Status: tool.CallStatus{WaitingFor: []operation.ID{op.ID}}, Operations: []operation.Operation{op}}}
}

func TestOperationPageOlderReceiptsAndLiveUpdateStayCurrent(t *testing.T) {
	ctx := t.Context()
	at := time.Now()
	call := operationReceiptItem(1, at)
	live := operation.Operation{ID: "op", Status: operation.StatusReady, ToolName: "Bash"}
	failed := live
	failed.Status = operation.StatusFailed
	failed.State = []byte(`{"TerminalError":"command exited 7","output":"not-retained"}`)
	receipt := operationReceiptStatus(2, at.Add(time.Second), live)
	tail := host.View{Generation: "g", Revision: 2, Running: true, History: host.HistoryPage{Items: []host.HistoryItem{receipt}, NextAfter: 2, Older: true}}
	m := NewModel("s")
	if err := m.seedTail(tail); err != nil {
		t.Fatal(err)
	}
	r := &operationPageClient{fakeClient: newFake(), before: host.View{
		Generation: "g", Revision: 3, History: host.HistoryPage{Items: []host.HistoryItem{call}, NextAfter: 1}, Operations: []operation.Operation{failed},
		HistoryReceipts: []host.HistoryReceipt{{Status: receipt.Data.(sessionstore.ToolCallStatus), At: receipt.RecordedAt, StartedAt: at}},
	}}
	if err := m.LoadOlder(ctx, r); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		s := m.Snapshot()
		if s.After != 2 || len(s.Entries) != 1 || len(s.Entries[0].Calls) != 1 || len(s.Operations) != 1 || len(s.Operations[0].State) != 0 {
			t.Fatalf("page changed live cursor or retained raw state: %+v", s)
		}
		got, _ := currentReceipt(s.Entries[0].Calls[0], s, UIState{Now: at})
		if got.Status != operation.StatusFailed || got.Reason != "command exited 7" || !got.StartedAt.Equal(at) {
			t.Fatalf("lost late receipt/start/reason: %+v", got)
		}
	}
	check()
	if err := m.apply(host.View{Generation: "g", Revision: 2, Running: true, Operations: []operation.Operation{live}}); err != nil {
		t.Fatal(err)
	}
	check()
	if err := m.apply(host.View{Generation: "g", Revision: 4, Running: true}); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestOperationPageWatchReconcilesGapWithoutReadingOldTerminal(t *testing.T) {
	r := &operationPageClient{fakeClient: newFake(), latest: make(map[operation.ID]operation.Operation)}
	live := operation.Operation{ID: "live", Status: operation.StatusAwaiting, ToolName: "Bash"}
	old := operation.Operation{ID: "old", Status: operation.StatusCompleted, ToolName: "Read"}
	r.view.Operations = []operation.Operation{old, live}
	r.before = r.view
	m := NewModel("s")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Watch(ctx, r, m, func() {}) }()
	defer func() { cancel(); <-done }()
	waitFor(t, func() bool { return m.Snapshot().Connected && len(m.Snapshot().Operations) == 2 })
	failed := live
	failed.Status = operation.StatusFailed
	failed.State = []byte(`{"TerminalError":"missed checkpoint"}`)
	r.mu.Lock()
	r.latest[live.ID] = failed
	r.view.Generation = "new"
	r.view.Revision = 2
	r.view.Operations = nil
	r.mu.Unlock()
	r.events <- host.Event{Kind: "gap"}
	waitFor(t, func() bool { s := m.Snapshot(); return s.Generation == "new" && s.Connected })
	// This event was queued before the ID read but the read could see ahead.
	r.events <- host.Event{Kind: "operation", Generation: "new", Revision: 3, Operation: &live}
	r.events <- host.Event{Kind: "progress", Generation: "new", Revision: 3, Progress: &host.Progress{Text: "barrier"}}
	waitFor(t, func() bool { return m.watchSnapshot().Revision == 3 })
	s := m.Snapshot()
	if len(s.Operations) != 2 || s.Operations[0].Status != old.Status || s.Operations[1].Status != failed.Status || s.operationReasons[live.ID] != "missed checkpoint" {
		t.Fatalf("gap or older event regressed receipt: %+v", s.Operations)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !reflect.DeepEqual(r.reads, []operation.ID{live.ID}) {
		t.Fatal("reread already settled operation", r.reads)
	}
}

func TestOperationPageWatchKeepsOvertakenCheckpoint(t *testing.T) {
	r := newFake()
	m := NewModel("s")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Watch(ctx, r, m, func() {}) }()
	defer func() { cancel(); <-done }()
	waitFor(t, func() bool { return m.Snapshot().Connected })
	r.mu.Lock()
	r.view.Revision = 5
	r.mu.Unlock()
	r.events <- host.Event{Kind: "item", Generation: "g", Revision: 1}
	waitFor(t, func() bool { return m.watchSnapshot().Revision == 5 })
	op := operation.Operation{ID: "overtaken", Status: operation.StatusCompleted, ToolName: "Read"}
	r.events <- host.Event{Kind: "operation", Generation: "g", Revision: 2, Operation: &op}
	waitFor(t, func() bool { return len(m.Snapshot().Operations) == 1 })
	if s := m.Snapshot(); s.Revision != 5 || s.Operations[0].ID != op.ID || s.Operations[0].Status != op.Status {
		t.Fatalf("operation lost when a page advanced the stream revision: %+v", s.Operations)
	}
}

func TestEnsureAnalysisRetainsOperationSummariesFromPagesAndConcurrentUpdate(t *testing.T) {
	at := time.Now()
	call := operationReceiptItem(1, at)
	live := operation.Operation{ID: "op", Status: operation.StatusReady, ToolName: "Bash"}
	completed := live
	completed.Status = operation.StatusCompleted
	status := operationReceiptStatus(2, at.Add(time.Second), live)
	m := NewModel("s")
	if err := m.seedTail(host.View{Generation: "g", Revision: 2, Running: true, History: host.HistoryPage{Items: []host.HistoryItem{status}, NextAfter: 2, Older: true}, Operations: []operation.Operation{live}}); err != nil {
		t.Fatal(err)
	}
	r := &operationPageClient{fakeClient: newFake()}
	r.view.History = host.HistoryPage{Items: []host.HistoryItem{call, status}, NextAfter: 2}
	r.view.Operations = []operation.Operation{live}
	r.onInspect = func() {
		if !m.observeOperation(host.Event{Generation: "g", Revision: 3, Kind: "operation", Operation: &completed}) {
			t.Fatal("failed to project concurrent completion")
		}
	}
	if err := m.EnsureAnalysis(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	report := m.Analysis(at.Add(2*time.Second), nil)
	if report.Tools.Calls != 1 || report.Tools.Completed != 1 || report.Tools.Unresolved != 0 {
		t.Fatalf("operation summary regressed on reconstruction: %+v", report.Tools)
	}
}
