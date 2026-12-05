package subagent

import (
	"slices"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

func TestSubscriptionChildStartsCanonicalEdges(t *testing.T) {
	const parent session.ID = "parent"
	config := &Template{Workspace: t.TempDir(), Runtime: []byte(`{}`), Layer: "worker"}
	start := func(id operation.ID, owner, child session.ID) operation.Operation {
		t.Helper()
		spec, err := NewSpec(Plan{Version: 1, Action: "start", ParentID: owner, ChildID: child,
			Template: "worker", Text: "task", Configuration: config})
		if err != nil {
			t.Fatal(err)
		}
		return operation.Operation{ID: id, Type: spec.Type, Version: spec.Version, State: spec.State,
			MaxOutputLength: spec.MaxOutputLength, Status: operation.StatusReady}
	}
	var full ChildStarts
	var minimal SubscriptionChildStarts
	apply := func(op operation.Operation, changed, valid, partial bool, want ...SubscriptionChildStart) {
		t.Helper()
		full.Apply(parent, op)
		if got := minimal.Apply(parent, op); got != changed {
			t.Fatalf("%s: edge changed = %t, want %t", op.ID, got, changed)
		}
		if got := minimal.Ordered(); !slices.Equal(got, want) {
			t.Fatalf("%s: ordered minimal edges = %+v, want %+v", op.ID, got, want)
		}
		gotFull := full.Ordered()
		if len(gotFull) != len(want) || full.ValidLineage() != valid || full.Partial() != partial {
			t.Fatalf("%s: full edges = %+v, valid lineage = %t, partial = %t", op.ID, gotFull, full.ValidLineage(), full.Partial())
		}
		for i, edge := range gotFull {
			if edge.ID != want[i].ID || edge.Handle != want[i].Handle || edge.Layer != "worker" || edge.Title != "task" {
				t.Fatalf("%s: wrong full edge %+v for %+v", op.ID, edge, want[i])
			}
		}
	}

	// Older start plans may omit ChildID; the canonical decoder derives it.
	z := start("z", parent, "")
	a := start("a", parent, ChildID(parent, "a"))
	zEdge, aEdge := SubscriptionChildStart{ChildID(parent, z.ID), z.ID}, SubscriptionChildStart{ChildID(parent, a.ID), a.ID}
	apply(z, true, true, false, zEdge)
	apply(a, true, true, false, aEdge, zEdge)
	z.Status = operation.StatusCompleted
	apply(z, false, true, false, aEdge, zEdge)
	if got := full.Ordered()[1].Status; got != operation.StatusCompleted {
		t.Fatalf("full edge status = %q", got)
	}

	// A mismatch in the parent, declared child, or operation identity must
	// not create (or preserve) a subscription edge.
	apply(start(a.ID, "elsewhere", ""), true, false, false, zEdge)
	apply(start(z.ID, parent, aEdge.ID), true, false, true)
	a.ID = "different-operation"
	apply(a, false, false, true)
}
