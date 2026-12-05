package host

import (
	"encoding/json/v2"
	"reflect"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func TestViewOperationsFollowTheActualPageAndLateReceipts(t *testing.T) {
	checkpoint := func(id operation.ID, status operation.Status) operation.Operation {
		return operation.Operation{ID: id, Type: "fixture", Version: 1, Status: status, State: []byte(` { "latest" : true } `),
			Execution: &operation.ExecutionMetadata{Dependencies: []operation.ID{"dependency"}}}
	}
	late := checkpoint("late", operation.StatusCompleted)
	statusOnly := checkpoint("status-only", operation.StatusFailed)
	waitOnly := checkpoint("waiting-for-only", operation.StatusCanceled)
	active := checkpoint("active", operation.StatusCanceling)
	unrelated := checkpoint("unrelated", operation.StatusCompleted)
	intent := checkpoint("intent", operation.StatusCompleted)
	spec, err := json.Marshal(operation.Spec{Type: intent.Type, Version: intent.Version, State: intent.State})
	if err != nil {
		t.Fatal(err)
	}
	control, err := json.Marshal(inbox.ControlMessage{Mode: inbox.DispatchOperation,
		Parameters: inbox.OperationIntent{OperationID: string(intent.ID), ToolName: "fixture", Spec: spec}})
	if err != nil {
		t.Fatal(err)
	}
	old := late
	old.Status, old.State = operation.StatusReady, []byte(`{"latest":false}`)
	s := &Session{Generation: "g", running: true, subscribers: map[uint64]chan Event{}, operations: map[operation.ID]operation.Operation{
		late.ID: late, statusOnly.ID: statusOnly, waitOnly.ID: waitOnly, active.ID: active, unrelated.ID: unrelated, intent.ID: intent,
	}}
	items := []sessionstore.Item{
		{Sequence: 1, Kind: sessionstore.ItemModelResponse, Data: sessionstore.ModelResponse{Response: llm.Response{Output: []llm.Item{{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "late-call", Name: "fixture"}}}}}},
		{Sequence: 2, Kind: sessionstore.ItemToolCallStatus, Data: sessionstore.ToolCallStatus{CallID: "other-call", Status: tool.CallStatus{WaitingFor: []operation.ID{waitOnly.ID}}, Operations: []operation.Operation{{ID: statusOnly.ID}}}},
		{Sequence: 3, Kind: sessionstore.ItemToolCallStatus, Data: sessionstore.ToolCallStatus{CallID: "late-call", Operations: []operation.Operation{old}}},
		{Sequence: 4, Kind: sessionstore.ItemInput, Data: inbox.Input{ID: "input", Kind: inbox.InputControl, Payload: control}},
	}
	for _, item := range items {
		appendHistoryFixture(s, item)
	}
	check := func(v View, err error, after sessionstore.Sequence, more bool, want ...operation.Operation) {
		t.Helper()
		if err != nil || v.History.NextAfter != after || v.History.More != more || len(v.Operations) != len(want) {
			t.Fatalf("after=%v more=%v operations=%+v err=%v", v.History.NextAfter, v.History.More, v.Operations, err)
		}
		for i, op := range want {
			if !reflect.DeepEqual(v.Operations[i], clone(op)) {
				t.Fatalf("checkpoint %d: got %+v, want latest %+v", i, v.Operations[i], op)
			}
			v.Operations[i].State[0] = '['
			v.Operations[i].Execution.Dependencies[0] = "mutated"
		}
	}
	v, err := s.Inspect(0, 1)
	check(v, err, 1, true, active)
	v, err = s.Inspect(1, 1)
	check(v, err, 2, true, active, statusOnly, waitOnly)
	v, err = s.Inspect(3, 1)
	check(v, err, 4, false, active, intent)
	v, err = s.InspectBefore(2, 128)
	check(v, err, 1, true, active, late)
	if len(v.HistoryReceipts) != 1 || !reflect.DeepEqual(v.HistoryReceipts[0].Status.Operations, []operation.Operation{old}) {
		t.Fatal("late receipt no longer contains its historical snapshot", v.HistoryReceipts)
	}
	v, err = s.Observe(t.Context(), 0)
	check(v, err, 4, false, active, intent, late, statusOnly, waitOnly)
	op, ok := s.Operation(unrelated.ID)
	if !ok || !reflect.DeepEqual(op, clone(unrelated)) {
		t.Fatal("out-of-page terminal Operation is not readable by ID", op)
	}
	if _, ok := s.Operation("missing"); ok {
		t.Fatal("looked up a nonexistent Operation")
	}
	sub, err := s.Subscribe(4, 5, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	check(sub.Initial, nil, 4, false, active)
	active.Status = operation.StatusCanceled
	s.setOperation(active)
	s.broadcast(Event{Kind: "operation", Operation: &active})
	event := <-sub.Events
	if event.Kind != "operation" || event.Revision != sub.Initial.Revision+1 || event.Operation == nil || !reflect.DeepEqual(*event.Operation, clone(active)) {
		t.Fatal("subscriber lost a terminal update without a new history item", event)
	}
	v, err = s.Inspect(4, 5)
	check(v, err, 4, false)
}
