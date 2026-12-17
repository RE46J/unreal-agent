package analysis

import (
	"bytes"
	"encoding/json/v2"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"reflect"
	"testing"
	"time"
)

func workCheckpoint(t *testing.T, parent, child, id, handle, key string, status operation.Status) operation.Operation {
	t.Helper()
	action := "start"
	if handle != "" {
		action = "continue"
	}
	p := subagent.Plan{Version: 1, ParentID: session.ID(parent), ChildID: session.ID(child), Action: action, WorkID: key, Handle: operation.ID(handle), Configuration: &subagent.Template{PurposeID: "private-role", PurposeRevision: 7}, Brief: subagent.BriefFields{AcceptanceCriteria: "private-criteria", MachineCheck: subagent.MachineCheck{Command: "private-command", Paths: "private-source"}}}
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := operation.NewRemoteJobSpec(operation.RemoteJobPlan{Type: subagent.PlanType, Version: 1, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	op := operation.Operation{ID: operation.ID(id), Type: spec.Type, Version: spec.Version, MaxOutputLength: spec.MaxOutputLength, State: spec.State, Status: status, ToolName: "SubagentStart"}
	if status == operation.StatusCompleted {
		state, err := operation.DecodeRemoteJobState(op)
		if err != nil {
			t.Fatal(err)
		}
		state.Handle = []byte(`{"FinishLocator":"private-locator","Check":{"Passed":true,"Changed":["private-source"],"Commits":["private-rev"]}}`)
		op.State, err = json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
	}
	return op
}

func TestWorkLinksAcrossHandoffAndArchive(t *testing.T) {
	root := NewTreeNode("private-root", true)
	lead := NewTreeNode("private-lead", false)
	origin := time.Unix(5000, 0).UTC()
	at := func(i int) time.Time { return origin.Add(time.Duration(i) * time.Second) }
	add := func(n *TreeNode, i int, data any) {
		n.Apply(sessionstore.Item{Sequence: sessionstore.Sequence(i), RecordedAt: at(i), Data: data})
	}
	activity := func(i int, kind, id string) {
		add(root, i, sessionstore.HostRecord{Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{Kind: kind, ID: id, StartedAt: at(i)}})
	}
	apply := func(i int, model string) {
		add(root, i, sessionstore.HostRecord{Kind: sessionstore.HostRuntimeApplied, Selection: &sessionstore.RuntimeSelection{Version: 1, Revision: uint64(i), Provider: "test", Model: model}})
	}
	review := func(i int, d string) {
		add(root, i, sessionstore.HostRecord{Kind: sessionstore.HostChildReview, ChildReview: &sessionstore.ChildReview{Handle: "private-op", ChildID: "private-lead", Decision: d, Reason: "private-reason"}})
	}
	apply(1, "A")
	add(root, 2, inbox.Input{Kind: inbox.InputExternal, ID: "private-input", Payload: []byte(`"private-message"`)})
	op := workCheckpoint(t, "private-root", "private-lead", "private-op", "", "private-work", operation.StatusReady)
	add(root, 3, sessionstore.ToolCallStatus{Operations: []operation.Operation{op}})
	root.Operation(op)
	activity(4, "child_queued", "private-op")
	apply(5, "B")
	activity(6, "child_start", "private-op")
	activity(7, "child_wait_begin", "")
	childOp := workCheckpoint(t, "private-lead", "private-worker", "private-grandchild", "", "", operation.StatusReady)
	add(lead, 8, sessionstore.ToolCallStatus{Operations: []operation.Operation{childOp}})
	activity(9, "child_wait_end", "")
	root.Operation(workCheckpoint(t, "private-root", "private-lead", "private-op", "", "private-work", operation.StatusCompleted))
	review(10, "reject")
	reopened := workCheckpoint(t, "private-root", "private-lead", "private-cont", "private-op", "", operation.StatusReady)
	add(root, 11, sessionstore.ToolCallStatus{Operations: []operation.Operation{reopened}})
	root.Operation(workCheckpoint(t, "private-root", "private-lead", "private-cont", "private-op", "", operation.StatusCompleted))
	review(12, "accept")
	apply(13, "A")
	next := workCheckpoint(t, "private-root", "private-other", "private-new", "", "private-work", operation.StatusReady)
	add(root, 14, sessionstore.ToolCallStatus{Operations: []operation.Operation{next}})
	d, err := contextstate.NewEvent("private-decision", contextstate.DecisionRecorded, contextstate.Decision{ID: "private-d", Decision: "private-decision", Children: []string{"private-op"}, Requests: []string{"private-input"}})
	if err != nil {
		t.Fatal(err)
	}
	add(root, 15, d)
	tree := ProjectedTree([]*TreeNode{root, lead}, at(20), false)
	got := projectWork(tree, &TreeReport{})
	if len(got.Attempts) != 4 || len(got.Judgments) != 2 || len(got.Requests) != 1 || len(got.Decisions) != 1 || len(got.Delays) != 1 {
		t.Fatalf("counts %+v", got)
	}
	a, b, c, g := got.Attempts[0], got.Attempts[1], got.Attempts[2], got.Attempts[3]
	if a.OrderedInterval == "" || a.OrderedInterval == b.OrderedInterval || a.OrderedInterval == c.OrderedInterval || b.OrderedInterval == c.OrderedInterval || a.OriginInterval != g.OriginInterval || g.ParentAttempt != a.Attempt {
		t.Fatalf("periods %+v", got)
	}
	if a.QueueSeconds == nil || *a.QueueSeconds != 2 || a.Check != "passed" || a.Version == "" || a.RevisionEvidence == "" || a.Scope == "" || a.SettingsRevision != 7 || !a.CriteriaSupplied || got.Delays[0].Until.Sub(got.Delays[0].From) != 2*time.Second {
		t.Fatalf("missing evidence %+v", got)
	}
	if got.Judgments[0].Attempt != a.Attempt || got.Judgments[1].Attempt != b.Attempt || got.Judgments[0].Interval != b.OrderedInterval || b.Previous != a.Attempt || c.Previous != b.Attempt || a.Work != c.Work || c.Relation != "reassigned" || a.PrecedingInput != got.Decisions[0].Requests[0] {
		t.Fatalf("work identity %+v", got)
	}
	data, err := json.Marshal(got)
	if err != nil || bytes.Contains(data, []byte("private-")) {
		t.Fatalf("unsafe projection %s %v", data, err)
	}
	var restored metricsSummary
	raw, err := json.Marshal(summarizeMetrics(root.acc.metrics))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	root.frozen = &frozenNode{metrics: thawMetrics(restored)}
	if again := projectWork(tree, &TreeReport{}); !reflect.DeepEqual(again, got) {
		t.Fatalf("replay changed work links %+v", again)
	}
}

func TestWorkMissingQueueAndOrphanReviewRemainUnknown(t *testing.T) {
	var w workLog
	w.observe("root", sessionstore.Item{Sequence: 4, Data: sessionstore.HostRecord{Kind: sessionstore.HostChildReview, ChildReview: &sessionstore.ChildReview{Handle: "unknown", ChildID: "unseen", Decision: "accept"}}})
	w.checkpoint("root", workCheckpoint(t, "root", "child", "op", "", "", operation.StatusReady), 5, time.Time{})
	if len(w.Judgments) != 1 || w.Judgments[0].Work != "" || w.Attempts[0].QueueSeconds != nil || w.Attempts[0].Check != "" {
		t.Fatal(w)
	}
}
