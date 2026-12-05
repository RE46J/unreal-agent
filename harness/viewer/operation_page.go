package viewer

import (
	"context"
	"errors"
	"io/fs"
	"slices"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

// ResolvePageOperations fills in formerly unfinished Operations that disappeared
// from a newer page. A terminal checkpoint outside that page is intentionally
// not sent in View. Callers pass only their previously unfinished IDs, after
// verifying the page epoch and revision (or when reconnecting across epochs).
func ResolvePageOperations(ctx context.Context, reader OperationReader, id session.ID, unfinished []operation.ID, v *host.View) ([]operation.ID, error) {
	if len(unfinished) == 0 {
		return nil, nil
	}
	present := make(map[operation.ID]bool, len(v.Operations))
	for _, op := range v.Operations {
		present[op.ID] = true
	}
	v.Operations = slices.Clip(v.Operations)
	var removed []operation.ID
	for _, oid := range unfinished {
		if present[oid] {
			continue
		}
		op, err := reader.Operation(ctx, id, oid)
		if errors.Is(err, fs.ErrNotExist) {
			removed = append(removed, oid)
			continue
		}
		if err != nil {
			return nil, err
		}
		v.Operations = append(v.Operations, op)
	}
	return removed, nil
}
