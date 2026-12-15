package localfile

import (
	"encoding/json/v2"
	"fmt"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent/reporting"
)

// Only state that can affect a later derived event or boundary pending count
// survives a record. In particular, text, artifacts and processed evidence
// belong to the full L2 projection, not to this analysis projection.
type analysisProjection struct {
	facts        contextFactInputs
	reports      reporting.AnalysisIndex
	applied      map[string]struct{}
	children     map[string]analysisChild
	settled      map[string]struct{}
	approvals    map[string]string // approval ID -> child handle (if any)
	waiting      map[string]analysisWait
	questions    map[string]struct{}
	operations   map[operation.ID]analysisOperation
	liveChildOps int
}

type analysisChild struct {
	state     contextstate.ChildStatus
	accept    contextstate.Acceptance
	endedBy   contextstate.Ending
	questions []record.Locator
}

func (c analysisChild) ended() bool {
	return c.state == contextstate.ChildFinished || c.state == contextstate.ChildFailed || c.state == contextstate.ChildCancelled
}

type analysisWait struct {
	handle          string
	childCompletion bool
}

type analysisOperation struct {
	typ             operation.Type
	version         operation.Version
	status          operation.Status
	childTool       bool
	localChildStart bool
}

func (op analysisOperation) liveChild() bool {
	return op.childTool && op.typ == operation.TypeRemoteJob && !terminalOperationStatus(op.status)
}

func (p *analysisProjection) setOperation(id session.ID, op operation.Operation) {
	if p.operations[op.ID].liveChild() {
		p.liveChildOps--
	}
	v := analysisOperation{typ: op.Type, version: op.Version, status: op.Status, childTool: op.ToolName == "SubagentStart"}
	if op.Type == operation.TypeRemoteJob {
		if job, err := operation.DecodeRemoteJobState(op); err == nil {
			if plan, ok := decodeChildPlan(job); ok {
				v.localChildStart = plan.Action == "start" && plan.ParentID == string(id)
			}
		}
	}
	if v.liveChild() {
		p.liveChildOps++
	}
	putAnalysis(&p.operations, op.ID, v)
}

func (p *analysisProjection) contextObserver(id session.ID, after sessionstore.Sequence, at time.Time, metrics *sessionstore.ContextFacts) contextObserver {
	return contextObserver{analysis: p, facts: &p.facts, reports: &p.reports,
		session: id, after: after, at: at, metrics: metrics}
}

func (p *analysisProjection) seen(id string) bool {
	_, seen := p.applied[id]
	return seen
}

func (p *analysisProjection) pending() contextstate.PendingCounts {
	counts := contextstate.PendingCounts{UserQuestions: len(p.questions), Approvals: len(p.approvals)}
	for _, child := range p.children {
		counts.ChildQuestions += len(child.questions)
	}
	return counts
}

func (p *analysisProjection) endedChild(handle string) bool {
	_, settled := p.settled[handle]
	return settled || p.children[handle].ended()
}

func (p *analysisProjection) applyExplicit(e contextstate.Event) error {
	if p.seen(e.ID) {
		return nil
	}
	if e.Version != contextstate.Version {
		p.apply(e.ID, nil)
		return nil
	}
	switch e.Kind {
	case contextstate.ChildChanged:
		return applyAnalysisEvent[contextstate.ChildUpdate](p, e)
	case contextstate.ApprovalChanged:
		return applyAnalysisEvent[contextstate.ApprovalUpdate](p, e)
	case contextstate.WaitChanged:
		return applyAnalysisEvent[contextstate.WaitUpdate](p, e)
	case contextstate.QuestionChanged:
		return applyAnalysisEvent[contextstate.Question](p, e)
	default:
		// These slots cannot affect analysis, but the canonical reducer still
		// validates them. Use it transiently rather than copy their schemas.
		var projection contextstate.Projection
		if err := projection.Apply(e); err != nil {
			return err
		}
		p.apply(e.ID, nil)
		return nil
	}
}

func applyAnalysisEvent[T any](p *analysisProjection, e contextstate.Event) error {
	var value T
	if err := json.Unmarshal(e.Data, &value); err != nil {
		return fmt.Errorf("context event %q (%s): %w", e.ID, e.Kind, err)
	}
	p.apply(e.ID, value)
	return nil
}

func (p *analysisProjection) apply(id string, value any) {
	putAnalysis(&p.applied, id, struct{}{})
	switch v := value.(type) {
	case contextstate.ChildUpdate:
		p.updateChild(v)
	case contextstate.ApprovalUpdate:
		if !v.AlreadyClosed {
			p.updateApproval(v.Approval)
		}
	case contextstate.Approval:
		p.updateApproval(v)
	case contextstate.WaitUpdate:
		p.updateWait(v)
	case contextstate.Question:
		p.updateQuestion(v)
	}
}

func (p *analysisProjection) updateChild(v contextstate.ChildUpdate) {
	child := analysisChild{state: v.State, accept: v.Accept, endedBy: v.EndedBy, questions: v.UnansweredQuestions}
	if child.ended() {
		for key, wait := range p.waiting {
			if wait.handle == v.Handle || wait.childCompletion && key == string(contextstate.WaitChildCompletion)+":"+v.Handle {
				delete(p.waiting, key)
			}
		}
		for id, handle := range p.approvals {
			if handle == v.Handle {
				delete(p.approvals, id)
			}
		}
	}
	if v.Reopened {
		delete(p.settled, v.Handle)
	}
	if _, settled := p.settled[v.Handle]; settled {
		return
	}
	if v.Accept == contextstate.AcceptAccepted || v.Accept == contextstate.AcceptRejected || v.CancelRecorded ||
		v.State == contextstate.ChildCancelled && (v.EndedBy == contextstate.EndedByCoordinatorCancel || v.EndedBy == contextstate.EndedByUserCancel) {
		delete(p.children, v.Handle)
		putAnalysis(&p.settled, v.Handle, struct{}{})
		return
	}
	putAnalysis(&p.children, v.Handle, child)
}

func (p *analysisProjection) updateApproval(v contextstate.Approval) {
	done := v.Decision != "" || p.endedChild(v.Handle)
	if done {
		delete(p.approvals, v.ID)
	} else {
		putAnalysis(&p.approvals, v.ID, v.Handle)
	}
	p.setWait(contextstate.WaitApproval, v.ID, v.Handle, done)
}

func (p *analysisProjection) updateQuestion(v contextstate.Question) {
	done := v.Status == contextstate.QuestionAnswered
	if done {
		delete(p.questions, v.ID)
	} else {
		putAnalysis(&p.questions, v.ID, struct{}{})
	}
	p.setWait(contextstate.WaitUserAnswer, v.ID, "", done)
}

func (p *analysisProjection) updateWait(v contextstate.WaitUpdate) {
	handle := v.Handle
	if handle == "" && v.Kind == contextstate.WaitChildCompletion {
		handle = v.ID
	}
	if !v.Resolved && p.endedChild(handle) {
		return
	}
	p.setWait(v.Kind, v.ID, v.Handle, v.Resolved)
}

func (p *analysisProjection) setWait(kind contextstate.WaitKind, id, handle string, done bool) {
	key := string(kind) + ":" + id
	if done {
		delete(p.waiting, key)
	} else {
		putAnalysis(&p.waiting, key, analysisWait{handle: handle, childCompletion: kind == contextstate.WaitChildCompletion})
	}
}

func putAnalysis[K comparable, V any](m *map[K]V, key K, value V) {
	if *m == nil {
		*m = make(map[K]V)
	}
	(*m)[key] = value
}
