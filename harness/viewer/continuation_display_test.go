package viewer

import (
	"encoding/json/v2"
	"slices"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

func TestContinuationReopensRetiredCardAndObservesNextFinish(t *testing.T) {
	for _, compact := range []bool{false, true} {
		name := "full"
		if compact {
			name = "compact"
		}
		t.Run(name, func(t *testing.T) {
			m := New(SubagentOptions())
			parent := view("parent", "g", 1)
			start := opFromSpec("z", startSpec(t, "parent", t.TempDir()))
			start.Status = operation.StatusCompleted
			id := subagent.ChildID("parent", start.ID)
			parent.Operations = []operation.Operation{start}
			must(t, m.Replace("parent", parent))
			c := NewClient(&topologyReader{}, m, nil)
			p := &Panel{client: c, parent: "parent", ctx: t.Context(), updates: make(chan struct{}, 1)}
			p.SetTopologyVisible(true)
			finish := func(n uint64) host.HistoryItem {
				return host.HistoryItem{Sequence: sessionstore.Sequence(1 + 2*n), RecordedAt: epoch.Add(time.Duration(n+1) * time.Minute), Kind: sessionstore.ItemHostRecord, Data: sessionstore.HostRecord{Version: 1, Kind: "finish", Finish: &sessionstore.FinishRecord{Version: 1, OperationID: "finish", Rework: n, Result: sessionstore.FinishResult{Status: "completed", Summary: "report"}}}}
			}
			must(t, m.Replace(id, view(id, "", 0, finish(0))))
			if compact {
				m.setChildDisplay(id, &childDisplay{Row: row(t, m, id)})
				m.retireChildDisplay(id)
			}
			if len(p.refreshTargets()) != 0 {
				t.Fatal("old results still polled")
			}
			spec, err := subagent.NewSpec(subagent.Plan{Version: 1, Action: "continue", Handle: start.ID, ParentID: "parent", Text: "follow up", Rework: 1})
			must(t, err)
			attempt := opFromSpec("a", spec)
			if compact {
				// The parent itself may have reached the panel as a compact lead.
				grand := view("root", "r", 1)
				must(t, m.Replace("root", grand))
				child, _, err := DecodeSubagent("parent", start)
				must(t, err)
				d := childDisplay{Row: Row{ID: "parent"}, Edges: []childDisplayEdge{{Handle: start.ID, Child: child, Status: operation.StatusAwaiting, Attempt: attempt.ID, Rework: 1}}}
				d.Edges[0].Child.Launch = Launching
				data, err := json.Marshal(d)
				must(t, err)
				var decoded childDisplay
				must(t, json.Unmarshal(data, &decoded))
				m.setChildDisplay("parent", &decoded)
			} else {
				must(t, m.Apply("parent", host.Event{Kind: "operation", Generation: "g", Revision: 2, Operation: &attempt}))
			}
			current := row(t, m, id)
			if current.Finish != nil || current.End != nil || current.ParentOperationStatus != operation.StatusAwaiting || current.ParentOperationID != start.ID || current.ParentAttemptID != attempt.ID || current.Launch != Launching || !slices.Contains(p.refreshTargets(), id) {
				t.Fatalf("previous result masked continuation %+v", current)
			}
			msg, err := json.Marshal(inbox.PeerMessage{Version: 1, Kind: "message", Sender: "parent", Target: string(id), Handle: string(start.ID), Rework: 1, Text: "follow up"})
			must(t, err)
			ack := host.HistoryItem{Sequence: 2, RecordedAt: epoch.Add(time.Second), Kind: sessionstore.ItemInput, Data: inbox.Input{ID: "continue:a", Kind: inbox.InputPeer, Payload: msg}}
			must(t, m.Replace(id, view(id, "", 0, finish(0), ack)))
			if r := row(t, m, id); r.Finish != nil || r.Launch != "" || r.ObservedRework != 1 {
				t.Fatalf("rework ack %+v", r)
			}
			must(t, m.Replace(id, view(id, "", 0, finish(0), ack, finish(1))))
			if r := row(t, m, id); r.Finish == nil || r.ObservedRework != 1 || len(p.refreshTargets()) != 0 {
				t.Fatalf("latest finish lost %+v", r)
			}
		})
	}
}
func TestParentCheckpointSettlesStaleDescendantWithNoInlineChildEnd(t *testing.T) {
	m := New(Options{DecodeChild: childDecoder})
	must(t, m.Replace("parent", parentView(operation.StatusAwaiting)))
	lead := view("child", "", 0, input(1, "old lead"))
	lead.Operations = []operation.Operation{{ID: "spawn", Type: "child", ToolName: "worker", Status: operation.StatusAwaiting}}
	must(t, m.Replace("child", lead))
	if row(t, m, "worker").ParentRuntime == RuntimeStopped {
		t.Fatal("live parent incorrectly stopped")
	}
	for _, status := range []operation.Status{operation.StatusCanceled, operation.StatusFailed, operation.StatusCompleted} {
		must(t, m.Replace("parent", parentView(status)))
		if r := row(t, m, "worker"); r.ParentOperationStatus != operation.StatusAwaiting || r.ParentRuntime != RuntimeStopped {
			t.Fatalf("stale worker, parent = %s, worker = %+v", status, r)
		}
	}
}
func TestQueuedStartDoesNotImplyWork(t *testing.T) {
	op := opFromSpec("s", startSpec(t, "parent", t.TempDir()))
	state, err := operation.DecodeRemoteJobState(op)
	must(t, err)
	ahead := 2
	id := subagent.ChildID("parent", op.ID)
	state.Handle, err = json.Marshal(subagent.Handle{Version: 1, ParentID: "parent", ChildID: id, OperationID: op.ID, QueuedAhead: &ahead})
	must(t, err)
	step, err := operation.UpdateRemoteJob(op, state, operation.StatusAwaiting)
	must(t, err)
	m := New(SubagentOptions())
	v := view("parent", "g", 1)
	v.Operations = []operation.Operation{*step.Operation}
	must(t, m.Replace("parent", v))
	if r := row(t, m, id); r.Launch != Queued {
		t.Fatalf("queued row %+v", r)
	}
}
