package host

import (
	"context"
	"maps"
	"slices"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func visitUnfinishedOperations(ops map[operation.ID]operation.Operation, visit func(operation.ID)) {
	for id, op := range ops {
		switch op.Status {
		case operation.StatusCompleted, operation.StatusFailed, operation.StatusCanceled:
		default:
			visit(id)
		}
	}
}

func visitViewOperations(v *View, visit func(operation.ID)) {
	for _, item := range v.History.Items {
		sessionstore.VisitOperationReferences(sessionstore.Item(item), visit)
	}
	for _, receipt := range v.HistoryReceipts {
		sessionstore.VisitOperationReferences(sessionstore.Item{Data: receipt.Status}, visit)
	}
}

func (r *sessionHistory) addViewOperations(ctx context.Context, v *View) error {
	selected, err := selectViewOperations(v, r.operations, func(id operation.ID) (operation.Operation, bool, error) {
		return r.operationAt(ctx, id)
	})
	if err != nil {
		return err
	}
	v.Operations = cloneViewOperations(selected)
	return nil
}

func selectViewOperations(v *View, current map[operation.ID]operation.Operation, lookup func(operation.ID) (operation.Operation, bool, error)) (map[operation.ID]operation.Operation, error) {
	selected := make(map[operation.ID]operation.Operation)
	visitUnfinishedOperations(current, func(id operation.ID) { selected[id] = current[id] })
	var err error
	seen := make(map[operation.ID]bool)
	visitViewOperations(v, func(id operation.ID) {
		if _, ok := selected[id]; ok || err != nil || seen[id] {
			return
		}
		seen[id] = true
		var op operation.Operation
		var ok bool
		op, ok, err = lookup(id)
		if err == nil && ok {
			selected[id] = op
		}
	})
	return selected, err
}

func cloneViewOperations(ops map[operation.ID]operation.Operation) []operation.Operation {
	if len(ops) == 0 {
		return nil
	}
	out := make([]operation.Operation, 0, len(ops))
	for _, id := range slices.Sorted(maps.Keys(ops)) {
		out = append(out, clone(ops[id]))
	}
	return out
}
