package subagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

type ControlRequest struct {
	ParentID         session.ID
	ParentGeneration string
	OperationID      operation.ID
	ChildID          session.ID
	InputID          inbox.ID
	Text             string
	// Request and Allow answer a child's approval request (ApproveChild).
	Request string `json:",omitzero"`
	Allow   bool   `json:",omitzero"`
	Review  string `json:",omitzero"`
}

func ReviewChild(ctx context.Context, owner *host.Session, r ControlRequest) (host.Receipt, error) {
	if _, err := validateControl(owner, r); err != nil {
		return host.Receipt{}, err
	}
	return owner.RecordChildReview(ctx, r.ParentGeneration, sessionstore.ChildReview{InputID: r.InputID, Handle: string(r.OperationID), ChildID: string(r.ChildID), Decision: r.Review, Reason: r.Text})
}

func validateControl(owner *host.Session, r ControlRequest) (operation.Operation, error) {
	if owner == nil || owner.ID != r.ParentID || owner.Generation != r.ParentGeneration {
		return operation.Operation{}, host.ErrStaleGeneration
	}
	if r.InputID == "" || len(r.Text) > 32768 {
		return operation.Operation{}, fmt.Errorf("invalid child control")
	}
	if op, ok := owner.Operation(r.OperationID); ok {
		p, err := DecodePlan(op)
		if err == nil && p.Action == "start" && p.ParentID == owner.ID && p.ChildID == r.ChildID {
			return op, nil
		}
	}
	return operation.Operation{}, fmt.Errorf("child ownership mismatch")
}

// ContinuationPlan binds the request to an ended attempt. Only the durable
// start can supply the template, runtime, brief and capabilities.
func ContinuationPlan(owner *host.Session, handle operation.ID, text string) (Plan, error) {
	if owner == nil {
		return Plan{}, fmt.Errorf("child owner unavailable")
	}
	start, ok := owner.Operation(handle)
	p, err := DecodePlan(start)
	if !ok || err != nil || p.Action != "start" || p.ParentID != owner.ID {
		return Plan{}, fmt.Errorf("child ownership mismatch")
	}
	id, rework := owner.ChildAttempt(handle)
	current, ok := owner.Operation(id)
	if !ok || !terminalStatus(current.Status) {
		return Plan{}, fmt.Errorf("child is running; use subagent send %s", handle)
	}
	next := Plan{Version: 1, Action: "continue", WorkID: p.WorkID, ParentID: owner.ID, Handle: handle, Text: text, Rework: rework + 1, Notify: true}
	return next, next.Validate()
}

func ContinueChild(ctx context.Context, owner *host.Session, r ControlRequest) (host.Receipt, error) {
	if _, err := validateControl(owner, r); err != nil {
		return host.Receipt{}, err
	}
	if old, ok := owner.OperationIntent(r.InputID); ok {
		var spec operation.Spec
		if old.ToolName != "SubagentStart" || json.Unmarshal(old.Spec, &spec) != nil {
			return host.Receipt{}, host.ErrConflict
		}
		p, err := DecodePlan(operation.Operation{ID: operation.ID(old.OperationID), Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength})
		if err != nil || p.Action != "continue" || p.Text != r.Text || p.Handle != r.OperationID {
			return host.Receipt{}, host.ErrConflict
		}
		return owner.SubmitOperation(ctx, r.ParentGeneration, r.InputID, operation.ID(old.OperationID), old.ToolName, spec)
	}
	plan, err := ContinuationPlan(owner, r.OperationID, r.Text)
	if err != nil {
		return host.Receipt{}, err
	}
	spec, err := NewSpec(plan)
	if err != nil {
		return host.Receipt{}, err
	}
	return owner.SubmitOperation(ctx, r.ParentGeneration, r.InputID, StartOperationID(owner.ID, r.InputID), "SubagentStart", spec)
}

func SteerChild(ctx context.Context, owner *host.Session, r ControlRequest) (host.Receipt, error) {
	if _, err := validateControl(owner, r); err != nil {
		return host.Receipt{}, err
	}
	spec, err := NewSpec(Plan{Version: 1, Action: "send", ParentID: owner.ID, Handle: r.OperationID, Text: r.Text})
	if err != nil {
		return host.Receipt{}, err
	}
	digest := sha256.Sum256([]byte(string(owner.ID) + "\x00" + string(r.InputID)))
	id := operation.ID("control-" + hex.EncodeToString(digest[:16]))
	return owner.SubmitOperation(ctx, r.ParentGeneration, r.InputID, id, "SubagentSend", spec)
}

// ApproveChild answers a request the child waits on, as its parent (U17).
func ApproveChild(ctx context.Context, owner *host.Session, r ControlRequest) (host.Receipt, error) {
	if _, err := validateControl(owner, r); err != nil {
		return host.Receipt{}, err
	}
	spec, err := NewSpec(Plan{Version: 1, Action: "approve", ParentID: owner.ID, Handle: r.OperationID, Request: r.Request, Allow: r.Allow})
	if err != nil {
		return host.Receipt{}, err
	}
	digest := sha256.Sum256([]byte(string(owner.ID) + "\x00" + string(r.InputID)))
	id := operation.ID("control-" + hex.EncodeToString(digest[:16]))
	return owner.SubmitOperation(ctx, r.ParentGeneration, r.InputID, id, "SubagentApprove", spec)
}
func CancelChild(ctx context.Context, owner *host.Session, r ControlRequest) (host.Receipt, error) {
	if _, err := validateControl(owner, r); err != nil {
		return host.Receipt{}, err
	}
	return owner.CancelChildOperation(ctx, r.ParentGeneration, r.InputID, r.OperationID)
}

// ResumeChild validates the ownership boundary. A live parent automatically
// resumes all nonterminal children on Host.Resume, never by launching a new
// child from a Viewer connection. Committed terminal outcomes are immutable.
func ResumeChild(ctx context.Context, owner *host.Session, r ControlRequest) error {
	op, err := validateControl(owner, r)
	if err != nil {
		return err
	}
	if err = context.Cause(ctx); err != nil {
		return err
	}
	if attempt, n := owner.ChildAttempt(r.OperationID); n != 0 {
		op, _ = owner.Operation(attempt)
	}
	if terminalStatus(op.Status) {
		return fmt.Errorf("terminal child cannot be resumed")
	}
	// No dispatch is necessary: the owning Coordinator already owns this op.
	select {
	case <-owner.Done():
		return host.ErrStopped
	default:
		return nil
	}
}
