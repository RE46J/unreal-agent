package identity

import (
	"encoding/json/v2"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

// Plan deliberately contains only canonical lineage and control
// fields. Host owns storage lifecycle; subagent owns execution and full plans.
type Plan struct {
	Version  uint32
	Rework   uint64
	Action   string
	ParentID session.ID
	ChildID  session.ID
	Handle   operation.ID
	Request  string
}

// OperationPlan reads the identity fields of a subagent operation.
func OperationPlan(op operation.Operation) (Plan, bool) {
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return Plan{}, false
	}
	return DecodePlan(state.Plan)
}

// DecodePlan checks both versions of the subagent envelope.
func DecodePlan(plan operation.RemoteJobPlan) (Plan, bool) {
	var p Plan
	ok := plan.Type == "subagent" && plan.Version == 1 && json.Unmarshal(plan.Data, &p) == nil && p.Version == 1
	return p, ok
}

// RecordHandle identifies the peer attributed to a start or a later control.
func (p Plan) RecordHandle(id, fallback operation.ID) operation.ID {
	if p.Action == "start" {
		return id
	}
	if p.Handle != "" {
		return p.Handle
	}
	return fallback
}
