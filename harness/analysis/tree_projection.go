package analysis

import (
	"bytes"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// NodeObservation pairs a projected prefix with its proven edge and compact
// facts. Facts, if present, describe the whole prefix, not only its new items.
type NodeObservation struct {
	Parent           session.ID
	Handle           operation.ID
	Template         string
	Title            string // normalized with subagent.ChildTaskTitle, never the task body
	Layer            string
	Selection        *sessionstore.RuntimeSelection
	Status           operation.Status
	Observed         bool
	Facts            *sessionstore.ContextFacts
	ArchivedEnd      time.Time
	LiveUsageRetryAt time.Time
}

// NewTreeNode creates a metadata-only analysis projection. Only the selected
// root needs the timeline, turn details and export telemetry. The caller
// serializes all updates and reads of a projection.
func NewTreeNode(id session.ID, root bool) *TreeNode {
	n := &TreeNode{acc: New(id)}
	n.acc.projected, n.acc.childOnly = true, !root
	n.acc.metrics.skipWaitSpans = !root
	return n
}

// Reset discards the previous prefix before replaying a replacement log.
// A frozen node is always a child.
func (n *TreeNode) Reset(header session.Session) {
	*n = *NewTreeNode(header.ID, n.frozen == nil && !n.acc.childOnly)
	n.acc.Created(header.CreatedAt)
}

// Apply consumes an item in sequence order. Historical tool-status receipts
// contribute evidence (including timing), not the latest Operation state.
func (n *TreeNode) Apply(item sessionstore.Item) {
	n.memo = nodeMemo{}
	n.acc.Apply(host.HistoryItem(item))
	n.after = item.Sequence
}

// Operation observes an initial or updated canonical checkpoint. A receipt
// can later mention the same ID without replacing its latest checkpoint.
func (n *TreeNode) Operation(op operation.Operation) {
	n.memo = nodeMemo{}
	if _, seen := n.acc.treeReceipts.before[op.ID]; !seen {
		if n.acc.treeReceipts.before == nil {
			n.acc.treeReceipts.before = make(map[operation.ID]operation.Status)
		}
		n.acc.treeReceipts.before[op.ID] = n.acc.operationStatus(op.ID)
	}
	n.acc.metrics.work.checkpoint(n.acc.id, op, n.after, time.Time{})
	n.acc.operations[op.ID] = summarizeOperation(op)
}

// Observe updates tree metadata without changing the replayed prefix. Facts
// are an immutable compact snapshot supplied by the caller.
func (n *TreeNode) Observe(o NodeObservation) {
	if n.frozen == nil {
		if len(n.acc.treeReceipts.receipts) != 0 {
			n.memo = nodeMemo{} // receipts insert events and settle call statuses
		}
		n.acc.finishTreeReceipts(n.after)
	}
	n.parent, n.handle, n.template = o.Parent, o.Handle, o.Template
	n.title, n.layer, n.selection = o.Title, o.Layer, publicSelection(o.Selection)
	n.status, n.observed, n.facts = o.Status, o.Observed, o.Facts
	n.archivedEnd, n.liveUsageRetryAt = o.ArchivedEnd, o.LiveUsageRetryAt
}

// ProjectedTree projects a breadth-first list with its selected root first.
// Callers keep the nodes stable while obtaining the report and observations.
func ProjectedTree(nodes []*TreeNode, observedAt time.Time, partial bool) *Tree {
	return &Tree{nodes: nodes, observedAt: observedAt, partial: partial}
}

type operationSummary struct {
	status                operation.Status
	rule                  string
	childStart, childWait bool
}

func summarizeOperation(op operation.Operation) operationSummary {
	return operationSummary{status: op.Status, rule: operationRoutingRule(op),
		childStart: op.ToolName == "SubagentStart", childWait: operationWaitsForChildren(op)}
}

func (a *Accumulator) operationStatus(id operation.ID) operation.Status {
	return a.operations[id].status
}

func publicSelection(selection *sessionstore.RuntimeSelection) *sessionstore.RuntimeSelection {
	if selection == nil {
		return nil
	}
	s := *selection
	s.Binding, s.RequestID = "", ""
	return &s
}

func (a *Accumulator) keepSelection(selection *sessionstore.RuntimeSelection) *sessionstore.RuntimeSelection {
	if a.projected {
		return publicSelection(selection)
	}
	return selection
}

func (a *Accumulator) observedModel() string {
	if a.childOnly {
		return a.lastChildModel
	}
	if len(a.turns) > 0 {
		return a.turns[len(a.turns)-1].ObservedModel
	}
	return ""
}

func (a *Accumulator) recordActivity(activity llm.ActivityRecord) {
	if a.childOnly {
		switch activity.Kind {
		case "native_bash", "native_tool":
			activity = llm.ActivityRecord{Kind: activity.Kind, ID: activity.ID, Tool: activity.Tool,
				StartedAt: activity.StartedAt, EndedAt: activity.EndedAt}
		case "provider_usage", "claude_usage":
			if activity.Usage == nil || activity.Kind == "provider_usage" && activity.ID == "" {
				return
			}
			u := *compactUsage(activity.Usage)
			u.Provider, u.AuthMethod, u.Fast, u.Charge = "", "", nil, nil
			activity = llm.ActivityRecord{Kind: activity.Kind, ID: activity.ID, Provider: activity.Provider,
				Model: activity.Model, Effort: activity.Effort, EndedAt: activity.EndedAt, Usage: &u}
		default:
			return
		}
	}
	if a.projected && !a.childOnly {
		activity.Usage = compactUsage(activity.Usage)
	}
	a.activities = append(a.activities, activity)
}

// Keep the usage counters/charge metadata, not provider response JSON. The
// viewer treats a non-null Raw value as proof that all-zero counters were
// reported, so preserve only that bit when the counters cannot prove it.
func compactUsage(usage *llm.Usage) *llm.Usage {
	if usage == nil || len(usage.Raw) == 0 {
		return usage
	}
	u := *usage
	u.Raw = nil
	if !bytes.Equal(usage.Raw, []byte("null")) && u.InputTokens == 0 && u.OutputTokens == 0 &&
		u.CachedInputTokens == 0 && u.CacheWriteInputTokens == 0 && u.ReasoningTokens == 0 {
		u.Raw = []byte("{}")
	}
	return &u
}
