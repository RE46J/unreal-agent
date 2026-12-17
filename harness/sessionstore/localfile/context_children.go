package localfile

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
)

// Read the observed wire fields without depending on the child executor,
// which itself uses the Session store.
type childBrief struct {
	Title      string `json:"title"`
	Purpose    string `json:"purpose"`
	Outputs    string `json:"outputs"`
	Verify     string `json:"verification"`
	Acceptance string `json:"acceptance_criteria"`
}

type childPlan struct {
	WorkID                                            string
	Rework                                            uint64
	Action, ParentID, Template, Handle, Text, Request string
	Allow                                             bool
	Configuration                                     *struct {
		Runtime   jsontext.Value
		PurposeID string
	}
	Brief childBrief
}

type childHandle struct {
	Check *struct {
		Passed bool
		NotRun string
	}
	Version       uint32
	Brief         *struct{ Fields childBrief }
	Finish        *sessionstore.FinishRecord
	FinishLocator record.Locator
	Approvals     []childApproval
}

type childApproval struct{ ID, Tool, Scope string }

type childCancellation struct {
	EndedBy contextstate.Ending
	Source  record.Locator
}

func decodeChildPlan(state operation.RemoteJobState) (childPlan, bool) {
	var p childPlan
	ok := state.Plan.Type == "subagent" && state.Plan.Version == 1 && json.Unmarshal(state.Plan.Data, &p) == nil
	return p, ok
}

func (o *contextObserver) lookupOperation(id operation.ID) operation.Operation {
	if index, ok := o.head.operationPositions[id]; ok {
		return o.head.Operations[index]
	}
	return operation.Operation{}
}

func (o *contextObserver) hasLiveChildOperation() bool {
	if o.analysis != nil {
		return o.analysis.liveChildOps != 0
	}
	return slices.ContainsFunc(o.head.Operations, func(op operation.Operation) bool {
		return op.ToolName == "SubagentStart" && op.Type == operation.TypeRemoteJob && !terminalOperationStatus(op.Status)
	})
}

func (o *contextObserver) childStartPlan(id operation.ID) (childPlan, operation.Status, bool) {
	if o.analysis != nil {
		op := o.analysis.operations[id]
		return childPlan{}, op.status, op.localChildStart
	}
	op := o.lookupOperation(id)
	if op.Type == operation.TypeRemoteJob && terminalOperationStatus(op.Status) && o.readOperation != nil {
		var err error
		op, err = o.readOperation(id)
		if err != nil {
			o.err = err
			return childPlan{}, "", false
		}
	}
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return childPlan{}, op.Status, false
	}
	p, ok := decodeChildPlan(state)
	return p, op.Status, ok && p.Action == "start" && p.ParentID == o.id()
}

func (o *contextObserver) childStarted(a *llm.ActivityRecord) {
	p, status, ok := o.childStartPlan(operation.ID(a.ID))
	if !ok || terminalOperationStatus(status) {
		return
	}
	child := o.child(a.ID, p)
	if child.Started.IsZero() {
		child.Started = a.StartedAt
	}
	if a.Model != "" {
		child.Model, child.Effort = a.Model, a.Effort
	}
	o.saveChild(child, childCancellation{})
}

func (o *contextObserver) currentChild(handle string) (contextstate.Child, bool) {
	if o.analysis != nil {
		child, ok := o.analysis.children[handle]
		return contextstate.Child{Handle: handle, State: child.state, Accept: child.accept,
			EndedBy: child.endedBy, UnansweredQuestions: child.questions}, ok
	}
	child, ok := o.state().Children.Current[handle]
	return child, ok
}

func (o *contextObserver) child(handle string, p childPlan) contextstate.Child {
	if child, ok := o.currentChild(handle); ok {
		return child
	}
	return newContextChild(handle, p)
}

func newContextChild(handle string, p childPlan) contextstate.Child {
	child := contextstate.Child{Handle: handle, Template: p.Template, State: contextstate.ChildRunning}
	child.WorkID = p.WorkID
	if p.Configuration != nil {
		child.PurposeID = p.Configuration.PurposeID
		if selection := sessionstore.SelectionFromConfiguration(p.Configuration.Runtime); selection != nil {
			child.Model, child.Effort = selection.Model, string(selection.Effort)
		}
	}
	setChildBrief(&child, p.Brief, p.Text)
	return child
}

func setChildBrief(child *contextstate.Child, brief childBrief, task string) {
	child.Title = firstContextLine(brief.Title)
	if child.Title == "" {
		child.Title = firstContextLine(task)
	}
	child.Purpose, child.Outputs = brief.Purpose, brief.Outputs
	child.Verification, child.AcceptanceCriteria = brief.Verify, brief.Acceptance
}

func (o *contextObserver) saveChild(child contextstate.Child, cancel childCancellation) {
	child.LastEvent = o.source
	o.add(contextstate.ChildChanged, child.Handle, contextstate.ChildUpdate{Child: child, CancelRecorded: cancel.Source != ""}, cancel.Source)
}

func (o *contextObserver) reviewChild(review sessionstore.ChildReview) {
	p, _, ok := o.childStartPlan(operation.ID(review.Handle))
	if !ok {
		return
	}
	child := o.child(review.Handle, p)
	child.Accept = contextstate.AcceptAccepted
	if review.Decision == "reject" {
		child.Accept = contextstate.AcceptRejected
	}
	child.LastEvent = o.source
	child.ReviewedBy = review.By
	o.add(contextstate.ChildChanged, child.Handle, contextstate.ChildUpdate{Child: child, Why: review.Reason})
}

func liveChild(child contextstate.Child) bool {
	return child.State == contextstate.ChildRunning || child.State == contextstate.ChildAsked || child.State == contextstate.ChildWaitingApproval
}

func (o *contextObserver) childInput(input inbox.Input, p inbox.PeerMessage) {
	if p.Sender != string(identity.ChildID(session.ID(p.Target), operation.ID(p.Handle))) {
		return // The child's own tasks and parent replies are other Peer inputs.
	}
	switch p.Kind {
	case "ended":
		delivered := o.reports.ObservePeer(p)
		if len(delivered) > 0 && p.Attempt != "" {
			delivered[0] = operation.ID(p.Handle)
		}
		o.queueChildReports(delivered, true, input.Deferred)
		if p.AutoAccepted {
			o.idleDone(p)
		}
	case "progress", "ready":
		o.recent("child_"+p.Kind, p.Text, p.Handle, "P1")
	case "message":
		if strings.HasPrefix(string(input.ID), "approval:") {
			o.recent("approval_forwarded", "", p.Handle, "A3")
			return
		}
		o.recent("child_question", p.Text, p.Handle, p.RuleID)
		if child, _ := o.currentChild(p.Handle); liveChild(child) {
			child.UnansweredQuestions = append(slices.Clone(child.UnansweredQuestions), o.source)
			if child.State != contextstate.ChildWaitingApproval {
				child.State = contextstate.ChildAsked
			}
			o.saveChild(child, childCancellation{})
		}
	}
}

// idleDone leaves the parent a line to read with its next request. The notice
// itself may be deferred or delivered; either way the row stays until the
// parent's response acknowledges the report.
func (o *contextObserver) idleDone(p inbox.PeerMessage) {
	var title string
	if plan, _, ok := o.childStartPlan(operation.ID(p.Handle)); ok {
		title = firstContextLine(plan.Brief.Title)
		if title == "" {
			title = firstContextLine(plan.Text)
		}
	}
	o.add(contextstate.IdleDoneAdded, p.Handle, contextstate.IdleDone{
		Handle: p.Handle, Title: title, Line: firstContextLine(p.Text), Report: p.ReportLocator,
	}, p.ReportLocator)
}

func (o *contextObserver) queueChildReports(handles []operation.ID, peer, deferred bool) {
	facts := o.facts
	for _, handle := range handles {
		if deferred {
			if facts.DeferredReports == nil {
				facts.DeferredReports = make(map[operation.ID]record.Locator)
			}
			facts.DeferredReports[handle] = o.source
			continue
		}
		if facts.PendingReports == nil {
			facts.PendingReports = make(map[operation.ID]reportOffer)
		}
		facts.PendingReports[handle] = reportOffer{Source: o.source, Peer: peer}
	}
}

func (o *contextObserver) projectDeferredReports() {
	facts := o.facts
	for handle, source := range facts.DeferredReports {
		if facts.PendingReports == nil {
			facts.PendingReports = make(map[operation.ID]reportOffer)
		}
		facts.PendingReports[handle] = reportOffer{Source: source, Peer: true}
	}
	clear(facts.DeferredReports)
}

func (o *contextObserver) offerChildReports(turn session.Turn) {
	facts := o.facts
	facts.ReportTurn = ""
	if turn.Type != session.TurnRegular {
		return
	}
	if turn.BatchInputs {
		o.projectDeferredReports()
	}
	for handle, offer := range facts.PendingReports {
		if turn.ToolContinuation != "" && !turn.BatchInputs && offer.Peer {
			continue
		}
		if facts.OfferedReports == nil {
			facts.OfferedReports = make(map[operation.ID]record.Locator)
		}
		facts.OfferedReports[handle] = offer.Source
		delete(facts.PendingReports, handle)
	}
	if len(facts.OfferedReports) != 0 {
		facts.ReportTurn = turn.ID
	}
}

func (o *contextObserver) acknowledgeChildReports(response sessionstore.ModelResponse) {
	facts := o.facts
	if response.TurnID != facts.ReportTurn || response.AdapterError || response.Response.Failure != nil {
		return
	}
	for handle, source := range facts.OfferedReports {
		o.add(contextstate.ChildReportSeen, string(handle), string(handle), source)
	}
	clear(facts.OfferedReports)
	facts.ReportTurn = ""
}

func (o *contextObserver) operationIntent(op operation.Operation) {
	if op.ToolName != "SubagentSend" && op.ToolName != "SubagentStart" {
		return
	}
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return
	}
	p, ok := decodeChildPlan(state)
	if !ok || p.ParentID != o.id() {
		return
	}
	if p.Action == "continue" && op.Status == operation.StatusReady {
		start, _, owned := o.childStartPlan(operation.ID(p.Handle))
		if !owned {
			return
		}
		child := newContextChild(p.Handle, start)
		child.Rework, child.LastEvent = p.Rework, o.source
		child.Attempt = string(op.ID)
		if p.WorkID != "" {
			child.WorkID = p.WorkID
		}
		delete(o.facts.PendingReports, operation.ID(p.Handle))
		delete(o.facts.DeferredReports, operation.ID(p.Handle))
		delete(o.facts.OfferedReports, operation.ID(p.Handle))
		o.add(contextstate.ChildChanged, p.Handle, contextstate.ChildUpdate{Child: child, Reopened: true})
		return
	}
	if p.Action != "send" {
		return
	}
	if o.facts.Replies == nil {
		o.facts.Replies = make(map[operation.ID][]record.Locator)
	}
	child, _ := o.currentChild(p.Handle)
	o.facts.Replies[op.ID] = slices.Clone(child.UnansweredQuestions)
}

func (o *contextObserver) cancelChildren(by string) {
	if o.analysis != nil {
		for id := range o.analysis.operations {
			o.cancelChild(id, by)
		}
		return
	}
	for _, op := range o.head.Operations {
		o.cancelChild(op.ID, by)
	}
}

func (o *contextObserver) cancelChild(id operation.ID, by string) {
	if o.analysis != nil {
		op := o.analysis.operations[id]
		if !op.childTool || terminalOperationStatus(op.status) {
			return
		}
	} else if op := o.lookupOperation(id); op.ToolName != "SubagentStart" || terminalOperationStatus(op.Status) {
		return
	}
	ending := contextstate.Ending("")
	switch by {
	case "coordinator":
		ending = contextstate.EndedByCoordinatorCancel
	case "user":
		ending = contextstate.EndedByUserCancel
	}
	if o.facts.Cancels == nil {
		o.facts.Cancels = make(map[operation.ID]childCancellation)
	}
	if _, exists := o.facts.Cancels[id]; !exists {
		o.facts.Cancels[id] = childCancellation{EndedBy: ending, Source: o.source}
	}
}

func (o *contextObserver) childOperation(op operation.Operation, previous operation.Status, state operation.RemoteJobState, p childPlan) {
	if p.ParentID != o.id() && p.Action != "parent" {
		return
	}
	if p.Action == "start" || p.Action == "continue" {
		o.childCheckpoint(op, previous, state, p)
		return
	}
	if !terminalOperationStatus(op.Status) || terminalOperationStatus(previous) {
		return
	}
	switch p.Action {
	case "send":
		questions, started := o.facts.Replies[op.ID]
		delete(o.facts.Replies, op.ID)
		if child, _ := o.currentChild(p.Handle); started && liveChild(child) &&
			op.Status == operation.StatusCompleted && state.TerminalResult == "Subagent send acknowledged" {
			child.Sends++
			child.UnansweredQuestions = slices.DeleteFunc(slices.Clone(child.UnansweredQuestions), func(q record.Locator) bool {
				return slices.Contains(questions, q)
			})
			if child.State == contextstate.ChildAsked && len(child.UnansweredQuestions) == 0 {
				child.State = contextstate.ChildRunning
			}
			o.saveChild(child, childCancellation{})
		}
	case "approve":
		if op.Status == operation.StatusCompleted {
			decision := "denied"
			if p.Allow {
				decision = "allow_once"
			}
			id := childApprovalID(p.Handle, p.Request)
			// The child's pending list can close before the explicit answer's
			// Operation completes. Both records are evidence of the same wait.
			open := o.approvalOpen(id)
			o.add(contextstate.ApprovalChanged, id, contextstate.ApprovalUpdate{
				Approval:      contextstate.Approval{ID: id, Handle: p.Handle, Decision: decision, TS: o.at, Locator: o.source},
				AlreadyClosed: !open,
			})
			o.recent("approval_answered", decision, p.Handle, "")
		}
	case "parent":
		var receipt struct {
			RuleID string `json:"rule_id"`
			Answer string `json:"answer"`
		}
		if op.Status == operation.StatusCompleted && json.Unmarshal(state.Handle, &receipt) == nil && receipt.RuleID != "" && receipt.Answer != "" {
			o.recent("routing_answered", "", o.facts.ParentHandle, receipt.RuleID)
		}
	}
}

func childApprovalID(handle, id string) string {
	return handle + ":" + id
}

func (o *contextObserver) childCheckpoint(op operation.Operation, previous operation.Status, job operation.RemoteJobState, p childPlan) {
	if terminalOperationStatus(previous) {
		return
	}
	var wire childHandle
	if len(job.Handle) != 0 {
		_ = json.Unmarshal(job.Handle, &wire)
	}
	ended := terminalOperationStatus(op.Status)
	if !ended && (op.Status != operation.StatusAwaiting || wire.Version != 1) {
		return
	}
	handle := string(op.ID)
	if p.Action == "continue" {
		handle = p.Handle
	}
	child := o.child(handle, p)
	child.Rework = p.Rework
	if p.Action == "continue" {
		child.Attempt = string(op.ID)
	}
	if check := wire.Check; check != nil {
		switch {
		case check.NotRun != "":
			child.Check = "not_run"
		case check.Passed:
			child.Check = "passed"
		default:
			child.Check = "failed"
		}
	}
	if wire.Brief != nil {
		task := p.Text
		if p.Action == "continue" {
			task = child.Title
		}
		setChildBrief(&child, wire.Brief.Fields, task)
	}
	o.childApprovals(handle, wire.Approvals, ended)
	if !ended {
		if child.Started.IsZero() {
			child.Started = o.at
		}
		child.State = contextstate.ChildRunning
		if len(child.UnansweredQuestions) > 0 {
			child.State = contextstate.ChildAsked
		}
		if len(wire.Approvals) > 0 {
			child.State = contextstate.ChildWaitingApproval
		}
		o.saveChild(child, childCancellation{})
		return
	}

	cancel := o.facts.Cancels[op.ID]
	delete(o.facts.Cancels, op.ID)
	child.Ended, child.UnansweredQuestions = o.at, nil
	child.EndedAfter = uint64(o.after)
	child.Report = wire.FinishLocator
	switch op.Status {
	case operation.StatusCompleted:
		child.State, child.EndedBy = contextstate.ChildFinished, contextstate.EndedByFinish
	case operation.StatusFailed:
		child.State, child.EndedBy = contextstate.ChildFailed, contextstate.EndedByFailure
		child.ResultFirstLine = firstContextLine(job.TerminalError)
	case operation.StatusCanceled:
		child.State, child.EndedBy = contextstate.ChildCancelled, cancel.EndedBy
	}
	if op.Status != operation.StatusCanceled {
		cancel = childCancellation{}
	}
	if wire.Finish != nil {
		child.ResultFirstLine = firstContextLine(wire.Finish.Result.Summary)
		if child.Report == "" {
			child.Report = o.source // Older checkpoints retain the full report here.
		}
	}
	o.saveChild(child, cancel)
	if wire.Finish == nil {
		return
	}
	o.recent("finish_delivered", "", handle, "F1", child.Report)
	loc := o.source
	if addr, err := child.Report.Address(); err == nil && addr.Kind == record.ChildReport {
		addr.Section = "changed-files"
		loc = addr.Locator()
	}
	for _, path := range wire.Finish.Result.ChangedFiles {
		o.artifact(path, handle, loc)
	}
}

func (o *contextObserver) approvalOpen(id string) bool {
	if o.analysis != nil {
		_, open := o.analysis.approvals[id]
		return open
	}
	_, open := o.state().Approvals.Current[id]
	return open
}

func (o *contextObserver) childApprovals(handle string, pending []childApproval, ended bool) {
	closeRemoved := func(id, owner string) {
		if owner == handle && (ended || !slices.ContainsFunc(pending, func(a childApproval) bool {
			return childApprovalID(handle, a.ID) == id
		})) {
			o.approval(id, handle, "", "", "closed")
		}
	}
	if o.analysis != nil {
		for id, owner := range o.analysis.approvals {
			closeRemoved(id, owner)
		}
	} else {
		for id, old := range o.state().Approvals.Current {
			closeRemoved(id, old.Handle)
		}
	}
	if ended {
		return
	}
	for _, a := range pending {
		id := childApprovalID(handle, a.ID)
		if !o.approvalOpen(id) {
			o.approval(id, handle, a.Tool, a.Scope, "")
		}
	}
}
