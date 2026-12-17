package analysis

import (
	"encoding/json/v2"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

// WorkLinks contains references, never prompt, report, command or path text.
// It is a projection, not another source of scheduling or acceptance state.
type WorkLinks struct {
	Requests  []WorkRequest  `json:",omitempty"`
	Attempts  []WorkAttempt  `json:",omitempty"`
	Judgments []WorkJudgment `json:",omitempty"`
	Decisions []WorkDecision `json:",omitempty"`
	Delays    []WorkDelay    `json:",omitempty"`
}

type WorkRequest struct {
	Session, ID, Interval string
	Sequence              sessionstore.Sequence
	At                    time.Time
}
type WorkAttempt struct {
	PrecedingInput                                           string   `json:",omitempty"`
	RequestedCandidate                                       string   `json:",omitempty"`
	RevisionEvidence                                         string   `json:",omitempty"`
	ChangedPaths                                             []string `json:",omitempty"`
	Work, Attempt, Parent, Child, Handle, Relation           string
	Previous, ParentAttempt, OriginInterval, OrderedInterval string `json:",omitempty"`
	Purpose                                                  string `json:",omitempty"`
	SettingsRevision                                         uint64 `json:",omitzero"`
	Sequence                                                 sessionstore.Sequence
	Ordered, Queued, Started, Finished                       time.Time `json:",omitzero"`
	QueueSeconds, FirstResponseSeconds                       *float64  `json:",omitzero"`
	Outcome, Check, Version                                  string    `json:",omitempty"`
	CriteriaSupplied, VerificationSupplied                   bool
	Scope                                                    string `json:",omitempty"`
}
type WorkJudgment struct {
	Parent, Child, Handle, Decision, By string
	Attempt, Work, Interval, Version    string `json:",omitempty"`
	Sequence                            sessionstore.Sequence
	At                                  time.Time
}
type WorkDecision struct {
	Session, ID                        string
	Interval                           string `json:",omitempty"`
	Sequence                           sessionstore.Sequence
	Requests, Handles, Steps, Evidence []string `json:",omitempty"`
}
type WorkDelay struct {
	Session, Kind               string
	Interval, Target            string `json:",omitempty"`
	Sequence                    sessionstore.Sequence
	From, Until, ScheduledUntil time.Time `json:",omitzero"`
}

func (w *WorkLinks) rows(emit func(kind, sessionID, intervalID string, value any)) {
	if w == nil {
		return
	}
	for _, x := range w.Requests {
		emit("input", x.Session, x.Interval, x)
	}
	for _, x := range w.Attempts {
		emit("attempt", x.Parent, x.OrderedInterval, x)
	}
	for _, x := range w.Judgments {
		emit("judgment", x.Parent, x.Interval, x)
	}
	for _, x := range w.Decisions {
		emit("decision", x.Session, x.Interval, x)
	}
	for _, x := range w.Delays {
		emit("delay", x.Session, x.Interval, x)
	}
}

type workLog struct {
	WorkLinks
	// Indexes are only used during replay. Frozen nodes are never appended to.
	owner          string
	byOp, byHandle map[string]int
	open           map[string]int
}

func workRef(kind, value string) string {
	if value == "" {
		return ""
	}
	return reportID(kind, value)
}

func (w *workLog) observe(id session.ID, item sessionstore.Item) {
	switch item.Data.(type) {
	case sessionstore.HostRecord, session.Turn, contextstate.Event, inbox.Input, sessionstore.ToolCallStatus:
	default:
		return
	}
	if w.owner == "" {
		w.owner = workRef("session", string(id))
	}
	self := w.owner
	switch v := item.Data.(type) {
	case sessionstore.HostRecord:
		if a := v.Activity; a != nil {
			switch a.Kind {
			case "child_queued", "child_start":
				if i, ok := w.byOp[a.ID]; ok {
					x := &w.Attempts[i]
					if a.Kind == "child_queued" && x.Queued.IsZero() {
						x.Queued = item.RecordedAt
					}
					if a.Kind == "child_start" && x.Started.IsZero() {
						x.Started = a.StartedAt
						if x.Started.IsZero() {
							x.Started = item.RecordedAt
						}
						x.QueueSeconds = workElapsed(x.Queued, x.Started)
					}
				}
			case "child_wait_begin":
				w.delay("descendants", WorkDelay{Session: self, Kind: "descendants_only", Sequence: item.Sequence, From: item.RecordedAt})
			case "child_wait_end":
				w.closeDelay("descendants", item.RecordedAt)
			case "host_start":
				// Interruption doesn't prove how long the prior process was waiting.
				clear(w.open)
			case "model_retry":
				w.closeDelay("retry", item.RecordedAt)
				w.delay("retry", WorkDelay{Session: self, Kind: "retry", From: item.RecordedAt, ScheduledUntil: a.RetryAt, Sequence: item.Sequence})
			case "usage_limit_wait":
				if !a.EndedAt.IsZero() || a.RetryAt.IsZero() {
					w.closeDelay("limit", item.RecordedAt)
				} else {
					w.delay("limit", WorkDelay{Session: self, Kind: "limit", From: item.RecordedAt, ScheduledUntil: a.RetryAt, Sequence: item.Sequence})
				}
			}
		}
		if rv := v.ChildReview; rv != nil && v.Kind == sessionstore.HostChildReview {
			j := WorkJudgment{Parent: self, Child: workRef("session", rv.ChildID), Handle: workRef("operation", rv.Handle), Sequence: item.Sequence, At: item.RecordedAt, By: "parent"}
			if rv.By == sessionstore.ReviewByHarness {
				j.By = "harness"
			}
			switch rv.Decision {
			case "accept", "reject":
				j.Decision = rv.Decision
			default:
				return
			}
			if i, ok := w.byHandle[rv.Handle]; ok && w.Attempts[i].Child == j.Child {
				x := w.Attempts[i]
				j.Attempt, j.Work, j.Version = x.Attempt, x.Work, x.Version
			}
			w.Judgments = append(w.Judgments, j)
		}
	case session.Turn:
		w.closeDelay("retry", item.RecordedAt)
	case contextstate.Event:
		if v.Version != contextstate.Version {
			return
		}
		switch v.Kind {
		case contextstate.DecisionRecorded:
			var d contextstate.Decision
			if json.Unmarshal(v.Data, &d) != nil {
				return
			}
			x := WorkDecision{Session: self, ID: workRef("decision", d.ID), Sequence: item.Sequence}
			for _, s := range d.Requests {
				x.Requests = append(x.Requests, workRef("request", s))
			}
			for _, s := range d.Children {
				x.Handles = append(x.Handles, workRef("operation", s))
			}
			for _, s := range d.Plan {
				x.Steps = append(x.Steps, workRef("step", s))
			}
			for _, s := range d.Basis {
				x.Evidence = append(x.Evidence, workRef("evidence", string(s)))
			}
			w.Decisions = append(w.Decisions, x)
		case contextstate.WaitChanged:
			var a contextstate.WaitUpdate
			if json.Unmarshal(v.Data, &a) != nil {
				return
			}
			switch a.Kind {
			case contextstate.WaitChildCompletion, contextstate.WaitApproval, contextstate.WaitUserAnswer, contextstate.WaitUsageLimit:
			default:
				return
			}
			key := string(a.Kind) + ":" + a.ID
			if a.Resolved {
				w.closeDelay(key, item.RecordedAt)
			} else {
				w.delay(key, WorkDelay{Session: self, Kind: string(a.Kind), Target: workRef("operation", a.Handle), Sequence: item.Sequence, From: item.RecordedAt})
			}
		}
	case inbox.Input:
		if v.Kind == inbox.InputExternal {
			w.Requests = append(w.Requests, WorkRequest{Session: self, ID: workRef("request", string(v.ID)), Sequence: item.Sequence, At: item.RecordedAt})
		}
		if v.Kind == inbox.InputControl {
			if op, err := sessionstore.DecodeOperationIntent(v); err == nil {
				w.checkpoint(id, op, item.Sequence, item.RecordedAt)
			}
		}
	case sessionstore.ToolCallStatus:
		for _, op := range v.Operations {
			w.checkpoint(id, op, item.Sequence, item.RecordedAt)
		}
	}
}

func (w *workLog) delay(key string, d WorkDelay) {
	if w.open == nil {
		w.open = make(map[string]int)
	}
	if _, ok := w.open[key]; ok {
		return
	}
	w.open[key] = len(w.Delays)
	w.Delays = append(w.Delays, d)
}
func (w *workLog) closeDelay(key string, at time.Time) {
	if i, ok := w.open[key]; ok {
		if !at.Before(w.Delays[i].From) {
			w.Delays[i].Until = at
		}
		delete(w.open, key)
	}
}
func workElapsed(a, b time.Time) *float64 {
	if a.IsZero() || b.IsZero() || b.Before(a) {
		return nil
	}
	return new(b.Sub(a).Seconds())
}

// The input or ready receipt gives an ordered time; later operation frames
// can carry a report/check even when no tool receipt is delivered (CLI).
func (w *workLog) checkpoint(parent session.ID, op operation.Operation, seq sessionstore.Sequence, at time.Time) {
	if op.Type != operation.TypeRemoteJob {
		return
	}
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil || state.Plan.Type != subagent.PlanType {
		return
	}
	var p struct {
		Action, ParentID, ChildID, Handle, WorkID string
		Configuration                             *struct {
			PurposeID       string
			PurposeRevision uint64
			PurposeChoice   *subagent.PurposeCandidate
		}
		Brief subagent.BriefFields
	}
	if json.Unmarshal(state.Plan.Data, &p) != nil || p.ParentID != string(parent) {
		return
	}
	id := string(op.ID)
	ended := op.Status == operation.StatusCompleted || op.Status == operation.StatusCanceled || op.Status == operation.StatusFailed
	if p.Action == "wait" {
		key := "child:" + id
		if ended {
			w.closeDelay(key, at)
		} else if !at.IsZero() {
			w.delay(key, WorkDelay{Session: workRef("session", string(parent)), Target: workRef("operation", p.Handle), Sequence: seq, Kind: "child_completion", From: at})
		}
		return
	}
	if (p.Action != "continue" && p.Action != "start") || p.ChildID == "" {
		return
	}
	i, ok := w.byOp[id]
	if !ok {
		if w.byOp == nil {
			w.byOp = make(map[string]int)
			w.byHandle = make(map[string]int)
		}
		handle := id
		if p.Action == "continue" {
			handle = p.Handle
		}
		x := WorkAttempt{Sequence: seq, Ordered: at, Attempt: workRef("operation", id), Work: workRef("job", string(parent)+"\x00"+id), Handle: workRef("operation", handle), Parent: workRef("session", string(parent)), Child: workRef("session", p.ChildID), Relation: "start", CriteriaSupplied: p.Brief.AcceptanceCriteria != "", VerificationSupplied: p.Brief.Verification != "" || p.Brief.MachineCheck.Set()}
		// Temporal context is useful, but never asserts that an intervening
		// question was the requirement. Decisions carry explicit links.
		if n := len(w.Requests); n > 0 {
			x.PrecedingInput = w.Requests[n-1].ID
		}
		if p.Configuration != nil {
			if choice := p.Configuration.PurposeChoice; choice != nil {
				raw, _ := json.Marshal(choice)
				x.RequestedCandidate = workRef("candidate", string(raw))
			}
			x.Purpose = workRef("purpose", p.Configuration.PurposeID)
			x.SettingsRevision = p.Configuration.PurposeRevision
		}
		if p.Action == "continue" {
			x.Relation = "unlinked_continuation"
			if index, ok := w.byHandle[handle]; ok && w.Attempts[index].Child == x.Child {
				prev := w.Attempts[index]
				x.Work, x.Previous, x.Relation = prev.Work, prev.Attempt, "continuation"
				x.Purpose, x.SettingsRevision, x.RequestedCandidate = prev.Purpose, prev.SettingsRevision, prev.RequestedCandidate
				x.CriteriaSupplied, x.VerificationSupplied = prev.CriteriaSupplied, prev.VerificationSupplied
			}
		}
		if p.WorkID != "" {
			x.Work = workRef("work", string(parent)+"\x00"+p.WorkID)
			if p.Action == "start" {
				x.Relation = "explicit"
			}
		}
		i = len(w.Attempts)
		w.byOp[id] = i
		w.byHandle[handle] = i
		w.Attempts = append(w.Attempts, x)
	}
	x := &w.Attempts[i]
	if x.Outcome != "" {
		if ended && x.Finished.IsZero() {
			x.Finished = at
		}
		return
	}
	if !ended {
		return
	}
	x.Outcome = string(op.Status)
	if !at.IsZero() {
		x.Finished = at
	}
	var h struct {
		FinishLocator string
		Check         *struct {
			Passed           bool
			NotRun           string
			Commits, Changed []string
		}
	}
	if json.Unmarshal(state.Handle, &h) == nil {
		x.Version = workRef("evidence", h.FinishLocator)
		if c := h.Check; c != nil {
			switch {
			case c.NotRun != "":
				x.Check = "not_run"
			case c.Passed:
				x.Check = "passed"
			default:
				x.Check = "failed"
			}
			if len(c.Commits) > 0 {
				x.RevisionEvidence = workRef("revision", c.Commits[len(c.Commits)-1])
			}
			for _, path := range c.Changed {
				x.ChangedPaths = append(x.ChangedPaths, workRef("path", path))
			}
			if p.Brief.MachineCheck.Paths != "" {
				x.Scope = workRef("scope", p.Brief.MachineCheck.Paths)
			}
		}
	}
}

// Parent-first tree traversal follows the same edge as the scheduler. A
// grandchild cannot inherit a new main merely because it finished later.
func projectWork(t *Tree, r *TreeReport) *WorkLinks {
	out := &WorkLinks{}
	// A snapshot is immutable to readers, so allocate exactly one output
	// buffer for each populated stream rather than growing a large history.
	var inputs, attempts, reviews, decisions, delays int
	for _, n := range t.nodes {
		if m := n.metrics(); m != nil {
			w := &m.work
			inputs += len(w.Requests)
			attempts += len(w.Attempts)
			reviews += len(w.Judgments)
			decisions += len(w.Decisions)
			delays += len(w.Delays)
		}
	}
	if inputs+attempts+reviews+decisions+delays == 0 {
		return nil
	}
	if inputs > 0 {
		out.Requests = make([]WorkRequest, 0, inputs)
	}
	if attempts > 0 {
		out.Attempts = make([]WorkAttempt, 0, attempts)
	}
	if reviews > 0 {
		out.Judgments = make([]WorkJudgment, 0, reviews)
	}
	if decisions > 0 {
		out.Decisions = make([]WorkDecision, 0, decisions)
	}
	if delays > 0 {
		out.Delays = make([]WorkDelay, 0, delays)
	}
	childRows := make(map[string]*SessionMetric, len(r.Sessions))
	for i := range r.Sessions {
		x := &r.Sessions[i]
		childRows[workRef("session", string(x.ID))] = x
	}
	byChild := map[string][]int{}
	prior := map[string]int{}
	for _, n := range t.nodes {
		m := n.metrics()
		if m == nil {
			continue
		}
		w := &m.work
		for _, x := range w.Requests {
			x.Interval = n.intervalAt(x.Sequence)
			out.Requests = append(out.Requests, x)
		}
		for _, x := range w.Attempts {
			x.OrderedInterval = n.intervalAt(x.Sequence)
			if n == t.nodes[0] {
				x.OriginInterval = x.OrderedInterval
			} else {
				// A session may have several attempts. Never use a later reopening.
				parents := byChild[x.Parent]
				for i := len(parents) - 1; i >= 0; i-- {
					p := out.Attempts[parents[i]]
					if len(parents) > 1 && (x.Ordered.IsZero() || p.Ordered.IsZero() || p.Ordered.After(x.Ordered)) {
						continue
					}
					x.ParentAttempt, x.OriginInterval = p.Attempt, p.OriginInterval
					break
				}
			}
			if i, ok := prior[x.Work]; ok && x.Relation == "explicit" {
				prev := out.Attempts[i]
				x.Previous, x.Relation = prev.Attempt, "same_work"
				if prev.Outcome != "" {
					x.Relation = "reassigned"
				}
			}
			if child := childRows[x.Child]; child != nil {
				if !x.Started.IsZero() {
					for _, req := range child.Requests {
						if req.Kind == "response" && !req.At.Before(x.Started) {
							x.FirstResponseSeconds = workElapsed(x.Started, req.At)
							break
						}
					}
				}
			}
			prior[x.Work] = len(out.Attempts)
			byChild[x.Child] = append(byChild[x.Child], len(out.Attempts))
			out.Attempts = append(out.Attempts, x)
		}
		for _, j := range w.Judgments {
			j.Interval = n.intervalAt(j.Sequence)
			out.Judgments = append(out.Judgments, j)
		}
		for _, d := range w.Decisions {
			d.Interval = n.intervalAt(d.Sequence)
			out.Decisions = append(out.Decisions, d)
		}
		for _, d := range w.Delays {
			d.Interval = n.intervalAt(d.Sequence)
			out.Delays = append(out.Delays, d)
		}
	}

	versions := map[string]string{}
	for id, indices := range byChild {
		for k, i := range indices {
			x := &out.Attempts[i]
			if k+1 == len(indices) {
				if c := childRows[id]; c != nil && x.Outcome != "" && x.Finished.IsZero() && !c.EndedAt.Before(x.Ordered) {
					x.Finished = c.EndedAt
				}
			} else if x.FirstResponseSeconds != nil {
				next := out.Attempts[indices[k+1]]
				if gap := workElapsed(x.Started, next.Ordered); gap == nil || *x.FirstResponseSeconds >= *gap {
					x.FirstResponseSeconds = nil
				}
			}
			versions[x.Attempt] = x.Version
		}
	}
	// The machine's acceptance can precede publication of the terminal checkpoint.
	for i := range out.Judgments {
		j := &out.Judgments[i]
		if j.By == "harness" && j.Version == "" {
			j.Version = versions[j.Attempt]
		}
	}
	return out
}
