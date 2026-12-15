package localfile

import (
	"encoding/json/v2"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/mutation"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func (head *sessionHead) applyOperationRecord(r operationRecord, offset int64) error {
	op := r.Operation
	o := head.contextObserver(r.RecordedAt)
	previous := o.lookupOperation(op.ID).Status
	if err := head.saveOperation(op); err != nil {
		return err
	}
	o.observeOperation(op, previous, offset)
	return o.err
}

func (o *contextObserver) observeOperation(op operation.Operation, previous operation.Status, offset int64) {
	o.source = record.Address{Kind: record.OperationCheckpoint, Session: o.id(), Operation: string(op.ID), Offset: offset}.Locator()
	o.operation(op, previous)
}

func (o *contextObserver) operation(op operation.Operation, previous operation.Status) {
	var job operation.RemoteJobState
	if op.Type == operation.TypeRemoteJob {
		job, _ = operation.DecodeRemoteJobState(op)
		if plan, ok := decodeChildPlan(job); ok {
			o.childOperation(op, previous, job, plan)
			if plan.Action == "start" || plan.Action == "continue" {
				o.queueChildReports(o.reports.ObserveOperation(op), false, false)
				return // The child-completion wait uses the handle.
			}
		}
	}
	switch {
	case op.Status == operation.StatusAwaiting && previous != operation.StatusAwaiting:
		o.wait(contextstate.WaitOperation, string(op.ID), "", op.ToolName, job.NextInspectionAt, false)
	case terminalOperationStatus(op.Status) && !terminalOperationStatus(previous):
		o.wait(contextstate.WaitOperation, string(op.ID), "", "", time.Time{}, true)
		if o.facts.Parent != "" {
			if rule := sessionstore.AutomaticPermissionRule(op); rule != "" {
				o.recent("permission_routed", op.ToolName, o.facts.ParentHandle, rule)
			}
		}
		if op.Status == operation.StatusCompleted {
			o.operationArtifacts(op, job)
		}
	}
}

func (o *contextObserver) operationArtifacts(op operation.Operation, job operation.RemoteJobState) {
	if op.Type == operation.TypeValue {
		for _, path := range operation.RecordedWritePaths(op) {
			o.artifact(path, "self", o.source)
		}
		return
	}
	if job.Plan.Type != "native_file" && job.Plan.Type != "structural_code" {
		return
	}
	var result struct {
		Mutation *mutation.Result `json:"mutation"`
	}
	if json.Unmarshal(job.Handle, &result) != nil || result.Mutation == nil {
		return
	}
	for _, target := range result.Mutation.Targets {
		if target.Code == mutation.Applied {
			o.artifact(target.Path, "self", o.source)
		}
	}
}
