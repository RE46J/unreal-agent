package coordinator

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"reflect"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func terminalChildSnapshot(t *testing.T, id operation.ID) operation.Operation {
	t.Helper()
	spec, err := operation.NewRemoteJobSpec(operation.RemoteJobPlan{Type: "subagent", Version: 1, Data: jsontext.Value(`{"action":"start"}`)})
	if err != nil {
		t.Fatal(err)
	}
	op := operation.Operation{ID: id, Type: spec.Type, Version: spec.Version, MaxOutputLength: spec.MaxOutputLength,
		State: spec.State, ToolName: "SubagentStart", Status: operation.StatusCompleted}
	return operation.WithIdempotency(operation.WithDependencies(op, []operation.ID{"dependency"}), jsontext.Value(`{"key":"test"}`))
}

func TestRestorePreservesTerminalOperationForCallbacks(t *testing.T) {
	store := emptyFakeStore()
	child := terminalChildSnapshot(t, "child")
	retained := terminalChildSnapshot(t, "retained")
	lost := terminalChildSnapshot(t, "lost")
	lost.Status = operation.StatusAwaiting
	store.resume.Operations = []operation.Operation{child, retained, lost}
	current := newTestCoordinator(store, newTestInbox(t), newFakeOperationManager(), contextbuilder.NewBuilder(), tool.NewRegistry(tool.StaticTranslators{}))
	want := map[operation.ID]operation.Operation{child.ID: child, retained.ID: retained, lost.ID: lost}
	current.dependencies.RetainOperation = func(_ context.Context, op operation.Operation) (bool, error) {
		if !reflect.DeepEqual(op, want[op.ID]) {
			t.Fatalf("retain callback lost its original snapshot: %#v", op)
		}
		delete(want, op.ID)
		return op.ID == retained.ID, nil
	}
	current.dependencies.InterruptedInput = func(op operation.Operation) (*inbox.Input, error) {
		if !reflect.DeepEqual(op, lost) {
			t.Fatalf("interrupted callback lost its original snapshot: %#v", op)
		}
		input := progressPeerInput(t, "interrupted:lost", "ended", "lost on restart")
		return &input, nil
	}
	completed := make(map[operation.ID]operation.Operation)
	current.dependencies.CompletedInput = func(op operation.Operation) (*inbox.Input, error) {
		completed[op.ID] = op
		return nil, nil
	}
	if err := current.restore(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(want) != 0 || len(store.appendedInputs) != 1 || store.appendedInputs[0].ID != "interrupted:lost" || len(store.savedOperations) != 1 {
		t.Fatal("restore changed notification or checkpoint cardinality")
	}
	canceled, err := operation.CancelUndispatched(lost)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(store.savedOperations[0], canceled) || len(current.state.operations) != 0 || len(current.completedChildren) != 2 || len(completed) != 0 {
		t.Fatal("restore changed canonical cancellation, retained full snapshots, or drained completion too early")
	}
	if err := current.recordChildCompletions(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(completed, map[operation.ID]operation.Operation{child.ID: child, lost.ID: canceled}) || current.completedChildren != nil {
		t.Fatal("read boundary changed completion callback payload or retention")
	}
}

func TestSettledChildStartUsesLatestSnapshotAndResetsOnFork(t *testing.T) {
	store := emptyFakeStore()
	current := newTestCoordinator(store, newTestInbox(t), newFakeOperationManager(), contextbuilder.NewBuilder(), tool.NewRegistry(tool.StaticTranslators{}))
	child := terminalChildSnapshot(t, "child")
	record := func(snapshots ...operation.Operation) {
		t.Helper()
		status := sessionstore.ToolCallStatus{TurnID: "old", CallID: "old-call", Operations: snapshots}
		if _, err := current.addItemToLocalState(sessionstore.Item{Kind: sessionstore.ItemToolCallStatus, Data: status}); err != nil {
			t.Fatal(err)
		}
	}
	if err := current.handleOperationUpdate(t.Context(), child); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("model failed")
	if err := current.failModelTurn(t.Context(), "", failure); err != nil || current.failedModel == nil || len(current.state.operations) != 0 {
		t.Fatal("a completed child stopped protecting the session from model failure")
	}
	other := child
	other.ToolName = "SubagentShow"
	record(other)
	if current.hasStartedChild() {
		t.Fatal("a newer non-start snapshot did not replace the start classification")
	}
	record(child, child)
	if current.state.settledStarts != 1 || !current.hasStartedChild() {
		t.Fatal("duplicate snapshots changed the start classification count")
	}
	if _, err := current.addItemToLocalState(sessionstore.Item{Kind: sessionstore.ItemFork, Data: sessionstore.Fork{ParentID: session.ID("parent")}}); err != nil {
		t.Fatal(err)
	}
	if current.hasStartedChild() || len(current.state.settled) != 0 || len(current.state.operationRefs) != 0 || current.failedModel != nil {
		t.Fatal("fork inherited old operation state or its model-failure protection")
	}
	if err := current.failModelTurn(t.Context(), "", failure); !errors.Is(err, failure) {
		t.Fatal("fork treated parent child-start history as its own")
	}
}
