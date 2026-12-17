package analysis

import (
	"maps"

	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// nodeMemo keeps report inputs derived from one node's replayed prefix, so a
// finished child is projected once per serving Host instead of on every read.
// Every change to the prefix clears it. Reports share these values: callers
// copy elements before changing them. The Host memory estimate omits them.
type nodeMemo struct {
	actor         *Executor
	tools         []ToolSample
	usage         []UsageSample
	context       ContextSignal
	project       contextSessionResult
	usageRole     string
	contextPrunes int
	projectKey    projectMemoKey
	toolsOK       bool
	usageOK       bool
	contextOK     bool
	projectOK     bool
}

type projectMemoKey struct {
	observed bool
	facts    *sessionstore.ContextFacts
	through  sessionstore.Sequence
	rows     int
	fallback ModelKey
	role     string
}

func (n *TreeNode) toolSamples() []ToolSample {
	if f := n.frozen; f != nil {
		return f.tools
	}
	m := &n.memo
	if !m.toolsOK {
		m.tools, m.toolsOK = n.acc.toolSamples(), true
	}
	return m.tools
}

func (n *TreeNode) usageSamples(role string) []UsageSample {
	m := &n.memo
	if !m.usageOK || m.usageRole != role {
		if f := n.frozen; f != nil {
			m.usage = withRole(f.usageSamples, role)
		} else {
			m.usage = n.acc.usageSamples(role)
		}
		m.usageRole, m.usageOK = role, true
	}
	return m.usage
}

func (n *TreeNode) contextSignal(prunes int) ContextSignal {
	if f := n.frozen; f != nil {
		s := f.context
		s.Legacy += prunes // the summary keeps the child's signal without prunes
		return s
	}
	m := &n.memo
	if !m.contextOK || m.contextPrunes != prunes {
		m.context, m.contextPrunes, m.contextOK = n.acc.context.dashboard(prunes), prunes, true
	}
	return m.context
}

// contextResult returns the node's context projection with its own rows
// already reported. The child review groups are filled per report. A frozen
// node keeps the projection for the selection and role that its tree derives;
// the reader thaws a summary only when the tree derives the same ones.
func (n *TreeNode) contextResult(fallback ModelKey, role string) contextSessionResult {
	if f := n.frozen; f != nil {
		r := f.contextResults[boolIndex(n.observed)]
		r.reviews = make(reviewGroups)
		return r
	}
	key := projectMemoKey{observed: n.observed, facts: n.facts, fallback: fallback, role: role}
	if n.facts != nil {
		key.through, key.rows = n.facts.Through, len(n.facts.Rows)
	}
	m := &n.memo
	if !m.projectOK || m.projectKey != key {
		m.project, m.projectKey, m.projectOK = n.projectContext(n.observed, fallback, role), key, true
	}
	r := m.project
	r.reviews = make(reviewGroups)
	return r
}

func (n *TreeNode) projectContext(observed bool, fallback ModelKey, role string) contextSessionResult {
	r := n.acc.context.project(observed, n.facts, n.acc.calls, fallback, role)
	// report() adds ratio fields to its receiver. Keep the projected
	// counts unchanged for the totals merged by every later report.
	r.groupRows, r.questionRows, r.reported = r.groups.clone().report(false), r.strategy.clone().report(true), true
	return r
}

func (g contextGroups) clone() contextGroups {
	out := make(contextGroups, len(g))
	for key, counts := range g {
		out[key] = maps.Clone(counts)
	}
	return out
}
