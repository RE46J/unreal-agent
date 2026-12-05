package coordinator

import (
	"reflect"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func TestReplayProjectionMatchesBeforeScratchRelease(t *testing.T) {
	base := emptyFakeStore()
	add := func(kind sessionstore.ItemKind, data any) {
		base.items = append(base.items, storedItem(sessionstore.Sequence(len(base.items)+1), kind, data))
	}
	add(sessionstore.ItemInput, externalEvent(t, 0, "parent-task", "Read fixture"))
	add(sessionstore.ItemTurn, session.Turn{ID: "parent-turn", Type: session.TurnRegular})
	call := llm.ToolCall{CallID: "old-call", Name: tool.ViewImageName, Arguments: `{}`}
	add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: "parent-turn", Response: llm.Response{Output: []llm.Item{
		{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Reading fixture"}},
		{Type: llm.ItemToolCall, Data: call},
	}}})
	add(sessionstore.ItemToolCallStatus, sessionstore.ToolCallStatus{TurnID: "parent-turn", CallID: call.CallID,
		Status: tool.CallStatus{WaitingFor: []operation.ID{"old-op"}}, Operations: []operation.Operation{{ID: "old-op", Status: operation.StatusCompleted}}})
	for len(base.items) < historyPageSize {
		add(sessionstore.ItemHostRecord, sessionstore.HostRecord{Kind: sessionstore.HostActivity})
	}
	add(sessionstore.ItemFork, sessionstore.Fork{ParentID: "parent", PreviousTurnID: "parent-turn"})
	add(sessionstore.ItemTurn, session.Turn{ID: "own-turn", PreviousTurnID: "parent-turn", Type: session.TurnRegular})
	ownCall := llm.ToolCall{CallID: "own-call", Name: tool.ViewImageName, Arguments: `{}`}
	add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: "own-turn", Response: llm.Response{Output: []llm.Item{{Type: llm.ItemToolCall, Data: ownCall}}}})
	ownOperation := operation.Operation{ID: "own-op", Status: operation.StatusCompleted, State: []byte(`{"result":"settled"}`)}
	add(sessionstore.ItemToolCallStatus, sessionstore.ToolCallStatus{TurnID: "own-turn", CallID: ownCall.CallID,
		Status: tool.CallStatus{WaitingFor: []operation.ID{ownOperation.ID}}, Operations: []operation.Operation{ownOperation}})
	add(sessionstore.ItemInput, progressPeerInput(t, "peer-progress", "progress", "first report"))
	add(sessionstore.ItemInput, progressPeerInput(t, "peer-ready", "ready", "hidden ready"))
	deferred := externalEvent(t, 0, "deferred-task", "second task")
	deferred.Deferred = true
	add(sessionstore.ItemInput, deferred)
	registry := tool.NewRegistry(tool.StaticTranslators{ViewImage: operationStatusTranslator{}}, tool.ViewImageName)
	boundary := storedItem(sessionstore.Sequence(len(base.items)+1), sessionstore.ItemHostRecord, sessionstore.HostRecord{Kind: sessionstore.HostContext,
		Context: &sessionstore.ContextRecord{Kind: "deferred_inputs"}})

	for _, mode := range []struct {
		name    string
		builder func(*testing.T) contextbuilder.Builder
	}{
		{"legacy", func(*testing.T) contextbuilder.Builder { return contextbuilder.NewBuilder() }},
		{"three-layer", appendOnlyTestBuilder},
	} {
		t.Run(mode.name, func(t *testing.T) {
			newCoordinator := func() *coordinator {
				return newTestCoordinator(base, newTestInbox(t), newFakeOperationManager(), mode.builder(t), registry)
			}
			// The reference applies the same records without releasing replay scratch or Operation bodies.
			reference := newCoordinator()
			reference.restoringOperations = true
			reference.dependencies.ContextBuilder.(interface{ BeginHistoryReplay() }).BeginHistoryReplay()
			var peer replayedPeerInput
			for _, item := range base.items {
				if err := reference.restoreItem(item, &peer); err != nil {
					t.Fatal(err)
				}
			}
			view := &restoreProbeStore{fakeStore: base}
			legacy, bounded := newCoordinator(), newCoordinator()
			bounded.dependencies.Sessions = view
			for _, current := range []*coordinator{legacy, bounded} {
				if err := current.restore(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if !reflect.DeepEqual(reference.state.operations[ownOperation.ID], ownOperation) {
				t.Fatal("reference did not retain the fork's own terminal snapshot")
			}
			for _, current := range []*coordinator{legacy, bounded} {
				if len(current.state.operations) != 0 || len(current.state.settled) != 1 || current.state.settled[ownOperation.ID].status != ownOperation.Status {
					t.Fatal("restore retained full or inherited terminal snapshots")
				}
			}
			if view.reads != 2 || view.closed != 1 || view.active {
				t.Fatal("fixture did not exercise the bounded two-page read")
			}
			for _, phase := range []string{"before deferred projection", "after deferred projection"} {
				build := func(c *coordinator) llm.Request {
					if phase == "after deferred projection" {
						if _, err := c.addItemToLocalState(boundary); err != nil {
							t.Fatal(err)
						}
					}
					r, err := c.dependencies.ContextBuilder.Build()
					if err != nil {
						t.Fatal(err)
					}
					return r.Request
				}
				want := build(reference)
				for _, current := range []*coordinator{legacy, bounded} {
					if got := build(current); !reflect.DeepEqual(got, want) {
						t.Fatalf("%s: request changed: got %+v, want %+v", phase, got, want)
					}
					if current.state.availableInputs != reference.state.availableInputs || current.wakingInputs() != reference.wakingInputs() || len(current.state.toolCalls) != 0 {
						t.Fatalf("%s: replay changed availability or reactivated inherited tools", phase)
					}
				}
			}
		})
	}
}
