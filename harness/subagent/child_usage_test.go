package subagent

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func TestInspectChildrenReadsSelectedTerminalResultsByID(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	store, err := localfile.New(dir)
	must(err)
	const parent session.ID = "owner"
	_, err = store.Create(ctx, parent)
	must(err)
	must(store.AppendInput(ctx, parent, inbox.Input{ID: "first", Kind: inbox.InputControl, Payload: []byte(`{"Mode":"heartbeat","Reason":"test"}`)}))
	for _, id := range []operation.ID{"selected", "other"} {
		spec, err := NewSpec(Plan{Version: 1, Action: "start", ParentID: parent, Template: string(id), Text: "task", Configuration: &Template{Workspace: dir, Runtime: []byte(`{}`)}})
		must(err)
		raw, err := json.Marshal(spec)
		must(err)
		payload, err := json.Marshal(inbox.ControlMessage{Mode: inbox.DispatchOperation, Parameters: inbox.OperationIntent{OperationID: string(id), ToolName: "SubagentStart", Spec: raw}})
		must(err)
		must(store.AppendInput(ctx, parent, inbox.Input{ID: inbox.ID(id), Kind: inbox.InputControl, Payload: payload}))
		op := operation.Operation{ID: id, Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength, ToolName: "SubagentStart", Status: operation.StatusReady}
		state, err := operation.DecodeRemoteJobState(op)
		must(err)
		state.Handle, err = json.Marshal(Handle{Version: 1, ParentID: parent, ChildID: ChildID(parent, id), OperationID: id,
			Finish: &sessionstore.FinishRecord{Version: 1, ModelTurnID: "finish", Result: sessionstore.FinishResult{Status: "completed", Summary: string(id) + " result"}}})
		must(err)
		step, err := operation.UpdateRemoteJob(op, state, operation.StatusCompleted)
		must(err)
		must(store.SaveOperation(ctx, parent, *step.Operation))
	}
	owner, err := host.New(ctx, host.Config{Directory: dir, Build: func(ctx context.Context, _ session.ID) (host.Runtime, error) {
		return host.Runtime{Builder: contextbuilder.NewBuilder(), LLM: endReportAdapter(func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
			return llm.Response{}, nil
		}), Tools: tool.NewRegistry(tool.StaticTranslators{}), Operations: operation.NewLocalOperationManager(ctx)}, nil
	}})
	must(err)
	defer owner.Close()
	s, err := owner.Resume(ctx, host.Options{ID: parent})
	must(err)
	v, err := s.Inspect(0, 1)
	must(err)
	if len(v.Operations) != 0 {
		t.Fatal("test must exercise out-of-page terminal Operations", v.Operations)
	}
	m, err := NewManager(ctx, Config{Owner: s, Directory: dir})
	must(err)
	defer m.Close()
	for _, plan := range []Plan{
		{Action: "show", ParentID: parent, Handle: "selected"},
		{Action: "wait", ParentID: parent, Template: "selected", WaitSeconds: 1},
	} {
		got, err := m.inspectChildren(ctx, plan)
		must(err)
		if !strings.Contains(got, "selected result") || strings.Contains(got, "other result") {
			t.Fatalf("%s returned incorrect results: %q", plan.Action, got)
		}
	}
	got, err := m.inspectChildren(ctx, Plan{Action: "list", ParentID: parent, InspectAll: true})
	must(err)
	if !strings.Contains(got, "selected · completed") || !strings.Contains(got, "other · completed") || strings.Contains(got, " result") {
		t.Fatalf("list was not summary-only: %q", got)
	}
}
