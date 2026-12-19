package host

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func mustHistory(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func appendHistoryIntent(ctx context.Context, store *localfile.Store, id session.ID, key string, op operation.Operation) error {
	wire, err := json.Marshal(operation.Spec{Type: op.Type, Version: op.Version, State: op.State, MaxOutputLength: op.MaxOutputLength})
	if err != nil {
		return err
	}
	payload, err := json.Marshal(inbox.ControlMessage{Mode: inbox.DispatchOperation, Parameters: inbox.OperationIntent{OperationID: string(op.ID), ToolName: op.ToolName, Spec: wire}})
	if err != nil {
		return err
	}
	return store.AppendInput(ctx, id, inbox.Input{ID: inbox.ID(key), Kind: inbox.InputControl, Payload: payload})
}

func TestRunningHistoryRetainsOnlyRecentItemsAndUnfinishedOperations(t *testing.T) {
	// Building this fixture syncs hundreds of records to disk. Give each
	// host lifecycle phase its own timeout after the fixture is ready.
	ctx := t.Context()
	directory := t.TempDir()
	store, err := localfile.New(directory)
	mustHistory(t, err)
	const id session.ID = "long-history"
	_, err = store.Create(ctx, id)
	mustHistory(t, err)
	body := strings.Repeat("synthetic old body ", 4096)
	oldInput := input("old-user", body)
	mustHistory(t, store.AppendInput(ctx, id, oldInput))
	previous := session.TurnID("original-turn")
	mustHistory(t, store.AppendTurn(ctx, id, session.Turn{ID: previous, Type: session.TurnCompaction}))
	const callID = "first-call"
	response := sessionstore.ModelResponse{TurnID: previous, Response: llm.Response{Stop: llm.StopComplete, Output: []llm.Item{
		{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: body}},
		{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: callID, Name: "Fixture", Arguments: `{"path":"example"}`}},
	}}}
	mustHistory(t, store.AppendModelResponse(ctx, id, response))
	const n = 150
	old := operation.Operation{ID: "old-work", ToolName: "Fixture", Type: operation.TypeValue, Version: operation.VersionValue,
		Status: operation.StatusReady, MaxOutputLength: operation.DefaultMaxOutputLength, State: jsontext.Value(`{"result":"initial tool state"}`)}
	status := sessionstore.ToolCallStatus{TurnID: previous, CallID: callID, Status: tool.CallStatus{WaitingFor: []operation.ID{old.ID}}, Operations: []operation.Operation{old}}
	mustHistory(t, store.AppendToolCallStatus(ctx, id, status))
	latest := old
	latest.Status, latest.State = operation.StatusCompleted, jsontext.Value(`{"result":"`+body+`"}`)
	mustHistory(t, store.SaveOperation(ctx, id, latest))
	for i := range n {
		op := old
		op.ID = operation.ID(fmt.Sprintf("done-%d", i))
		mustHistory(t, appendHistoryIntent(ctx, store, id, string(op.ID), op))
		op.Status, op.State = operation.StatusCompleted, jsontext.Value(`{"result":"unreferenced old operation"}`)
		mustHistory(t, store.SaveOperation(ctx, id, op))
	}
	// The receipt is later than the historical response and will itself be
	// outside the tail by the time a viewer loads the opening call.
	status.Operations = []operation.Operation{latest}
	mustHistory(t, store.AppendToolCallStatus(ctx, id, status))
	const receiptSeq = 5 + n
	latest.State = jsontext.Value(`{"result":"latest standalone checkpoint"}`)
	mustHistory(t, store.SaveOperation(ctx, id, latest))
	for i := range n {
		mustHistory(t, store.AppendInput(ctx, id, input(fmt.Sprintf("turn-input-%d", i), "synthetic recent input")))
		turn := session.TurnID(fmt.Sprintf("turn-%d", i))
		mustHistory(t, store.AppendTurn(ctx, id, session.Turn{ID: turn, PreviousTurnID: previous, Type: session.TurnRegular}))
		mustHistory(t, store.AppendModelResponse(ctx, id, sessionstore.ModelResponse{TurnID: turn, Response: llm.Response{Stop: llm.StopComplete}}))
		previous = turn
	}
	_, original, _, err := store.ReadSnapshot(ctx, id)
	mustHistory(t, err)

	var requests atomic.Int32
	build := factory(modelFunc(func(ctx context.Context, r llm.Request, o llm.RequestOptions) (llm.Response, error) {
		requests.Add(1)
		return echo(ctx, r, o)
	}))
	h, err := New(t.Context(), Config{Directory: directory, Build: build})
	mustHistory(t, err)
	defer h.Close()
	ctx = timeout(t)
	s, err := h.Resume(ctx, Options{ID: id})
	mustHistory(t, err)
	waitSelection(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.coordinatorIdle && s.running
	})
	tail, err := s.InspectBefore(0, 128)
	mustHistory(t, err)
	memory := h.MemorySnapshot().Sessions
	if requests.Load() != 0 || memory.Running != 1 || memory.Items != 128 || memory.Operations != 0 || memory.States != 0 || memory.StateBytes != 0 ||
		len(tail.History.Items) != 128 || !tail.History.Older || tail.History.NextAfter <= sessionstore.Sequence(len(original)) {
		t.Fatalf("idle resident projection=%+v tail=%d through=%d original=%d requests=%d", memory, len(tail.History.Items), tail.History.NextAfter, len(original), requests.Load())
	}
	s.mu.Lock()
	if len(s.items) != 128 || cap(s.items) > 128 || len(s.terminalOperations) != n+1 || s.submissions[oldInput.ID].pending != nil || s.historyReceipts[callID].sequence != receiptSeq {
		t.Error("Host retained more than its resident tail/current work or lost a canonical position")
	}
	s.mu.Unlock()
	opening, err := s.InspectBefore(4, 1)
	mustHistory(t, err)
	if len(opening.History.Items) != 1 || !reflect.DeepEqual(opening.History.Items[0], ProjectHistoryItem(original[2])) ||
		len(opening.HistoryReceipts) != 1 || !reflect.DeepEqual(opening.HistoryReceipts[0].Status, original[receiptSeq-1].Data) ||
		!opening.HistoryReceipts[0].StartedAt.Equal(original[3].RecordedAt) || !opening.HistoryReceipts[0].At.Equal(original[receiptSeq-1].RecordedAt) ||
		len(opening.Operations) != 1 || !reflect.DeepEqual(opening.Operations[0], latest) || !reflect.DeepEqual(opening.History.CopyContext.InternalTurns, []session.TurnID{"original-turn"}) {
		t.Fatal("old history, late receipt, latest checkpoint, or copy scope differs from canonical history")
	}
	refs := s.RecordReferences(HistoryItem{Sequence: 3}) // use canonical data, not a caller payload
	if len(refs) != 2 || refs[1].Turn != "original-turn" || refs[1].Call != callID || refs[1].Locator != (record.Address{Session: string(id), Kind: record.ToolCall, Sequence: 3, Part: 1}).Locator() {
		t.Fatalf("old RecordReferences=%+v", refs)
	}
	op, ok := s.Operation(latest.ID)
	if !ok || !reflect.DeepEqual(op, latest) {
		t.Fatal("terminal Operation lookup lost its full canonical value")
	}
	oldReceipt, err := s.Submit(ctx, s.Generation, oldInput)
	if err != nil || oldReceipt.Sequence != 1 || oldReceipt.Locator != record.Input(string(id), 1, record.UserMessage) {
		t.Fatal("old committed input lost its receipt", oldReceipt, err)
	}
	if _, err := s.Submit(ctx, s.Generation, input(string(oldInput.ID), "different body")); !errors.Is(err, ErrConflict) {
		t.Fatal("old committed input no longer detects conflicts", err)
	}
	if intent, ok := s.OperationIntent("done-0"); !ok || intent.OperationID != "done-0" {
		t.Fatal("evicted operation intent cannot be retried", intent, ok)
	}
	t.Logf("running: canonical items=%d, terminal operations=%d, resident items=%d, resident Operations/States/StateBytes=%d/%d/%d", tail.History.NextAfter, n+1, memory.Items, memory.Operations, memory.States, memory.StateBytes)
	stop(t, s)
	assertInteractiveReleased(t, h, s)
	ctx = timeout(t)
	resumed, err := h.Resume(ctx, Options{ID: id})
	mustHistory(t, err)
	if resumed.Generation == s.Generation {
		t.Fatal("resume did not replace the generation")
	}
	if got, err := resumed.Submit(ctx, resumed.Generation, oldInput); err != nil || got != oldReceipt {
		t.Fatal("resumed generation lost the original input receipt", got, err)
	}
	if got, ok := resumed.Operation(latest.ID); !ok || !reflect.DeepEqual(got, latest) {
		t.Fatal("resume lost terminal checkpoint")
	}
	// Independent checkpoints have no Item sequence. Even a one-off read of
	// the detached generation must use its original committed byte boundary.
	newer := latest
	newer.State = jsontext.Value(`{"result":"resumed checkpoint"}`)
	mustHistory(t, (&serializedStore{resumed}).SaveOperation(ctx, resumed.ID, newer))
	if got, ok := s.Operation(latest.ID); !ok || !reflect.DeepEqual(got, latest) {
		t.Fatal("old stopped generation picked up the resumed Operation", got, ok)
	}
	s.mu.Lock()
	if s.historyLoaded || s.stoppedHistory != nil || len(s.items) != 0 {
		t.Error("temporary old-generation lookup retained its history")
	}
	s.mu.Unlock()
	const branchID session.ID = "long-history-fork"
	ctx = timeout(t)
	_, err = store.Fork(ctx, branchID, id, previous)
	mustHistory(t, err)
	branch, err := h.Resume(ctx, Options{ID: branchID})
	mustHistory(t, err)
	inherited, err := branch.InspectBefore(4, 1)
	mustHistory(t, err)
	if len(inherited.History.Items) != 1 || !reflect.DeepEqual(inherited.History.Items[0], opening.History.Items[0]) || len(inherited.Operations) != 0 || len(inherited.HistoryReceipts) != 1 || len(inherited.HistoryReceipts[0].Status.Operations) != 0 {
		t.Fatal("fork lost historical response or inherited executable Operations")
	}
	for _, id := range []operation.ID{latest.ID, "done-0"} {
		if _, ok := branch.Operation(id); ok {
			t.Fatal("fork owned inherited Operation", id)
		}
	}
}
