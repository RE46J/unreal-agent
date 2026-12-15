package contextbuilder

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestStateShowExcerptLinksToOriginalOperation(t *testing.T) {
	f := newContextFixture(t, "openai-codex", contextengine.Config{})
	f.b.SetWindowSource("fixture", nil)
	f.user(t, "start", "Inspect the state.")
	f.item(t, sessionstore.ItemTurn, session.Turn{ID: "turn", Type: session.TurnRegular})
	call := fixtureCall("show", "StateShow", `{"max_output_length":128}`)
	f.item(t, sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: "turn", Response: llm.Response{Output: []llm.Item{call}}})
	job := operation.RemoteJobState{Plan: operation.RemoteJobPlan{Type: contextstate.OperationType, Version: 1, Data: []byte(`{"Action":"StateShow","Args":{}}`)}}
	job.Handle = []byte(`{"rules":{"rule":{"excerpt":"` + strings.Repeat("内容", 500) + `"}}}`)
	raw, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	op := operation.Operation{ID: "op", Type: operation.TypeRemoteJob, Version: operation.VersionRemoteJob, State: raw, MaxOutputLength: 128, Status: operation.StatusCompleted}
	status := sessionstore.ToolCallStatus{TurnID: "turn", CallID: "show", Operations: []operation.Operation{op}}
	status.Status.WaitingFor = []operation.ID{op.ID}
	f.sequence++
	item := sessionstore.Item{Sequence: f.sequence, Kind: sessionstore.ItemToolCallStatus, Data: status}
	f.b.SetHistoryItem(item)
	f.b.AddToolResult("show", []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: string(job.Handle)}}, false)
	f.b.ObserveHistory(item)
	built, err := f.b.Build()
	if err != nil {
		t.Fatal(err)
	}
	text := requestText(built)
	if strings.Count(text, "内容") > 64 || !strings.Contains(text, "bytes truncated") || !strings.Contains(text, "rec:fixture/output/op/state") {
		t.Fatalf("missing excerpt or original receipt locator: %s", text)
	}
}
