package analysis

import (
	"unsafe"

	"github.com/unreallabsai/unreal-agent/harness/session"
)

const rootMemoryBytes = int64(unsafe.Sizeof(rootProjection{}) + unsafe.Sizeof(session.ID("")) + unsafe.Sizeof((*rootProjection)(nil)))

func sliceMemory[T any](s []T) int64 {
	var element T
	return int64(cap(s)) * int64(unsafe.Sizeof(element))
}

func mapMemory[K comparable, V any](m map[K]V) int64 {
	var key K
	var value V
	return int64(len(m)) * int64(unsafe.Sizeof(key)+unsafe.Sizeof(value))
}

// Size of inline values plus the named immediate slice capacities and occupied
// map key/value slots. This structural estimate omits map buckets/spare space,
// strings, optional pointees, deep metadata, sharing and allocator overhead.
// It is a trend metric, not a heap measurement or an upper bound.
func (n *storedTreeNode) updateMemoryEstimate() int64 {
	p := n.projection
	next := int64(unsafe.Sizeof(*n)+unsafe.Sizeof(*p)+unsafe.Sizeof(session.ID(""))+unsafe.Sizeof(n)) + sliceMemory(p.exportUsage) +
		n.cursor.EstimatedRetainedBytes() + n.starts.EstimatedRetainedBytes()
	if f := p.frozen; f != nil {
		next += f.estimatedRetainedBytes()
		if e := n.edges; e != nil {
			next += int64(unsafe.Sizeof(*e)) + sliceMemory(e.starts)
		}
	} else {
		a := p.acc
		m, c := a.metrics, &a.context
		next += int64(unsafe.Sizeof(*a)+unsafe.Sizeof(*m)) +
			sliceMemory(a.activities) + sliceMemory(a.compactions) + sliceMemory(a.turns) + sliceMemory(a.events) + sliceMemory(a.errors) +
			sliceMemory(a.providerOK) + sliceMemory(a.approvalSpans) + sliceMemory(a.treeReceipts.receipts) +
			mapMemory(a.usagePositions) + mapMemory(a.turnIndex) + mapMemory(a.continuations) + mapMemory(a.calls) + int64(len(a.calls))*int64(unsafe.Sizeof(call{})) +
			mapMemory(a.nestedTools) + mapMemory(a.operations) + mapMemory(a.routingInputs) + mapMemory(a.deliveredReports) +
			mapMemory(a.approvalStarts) + mapMemory(a.treeReceipts.before) + m.estimatedRetainedBytes() +
			sliceMemory(c.positions) + sliceMemory(c.windows) + int64(len(c.windows))*int64(unsafe.Sizeof(contextWindowLog{})) +
			sliceMemory(c.invocations) + int64(len(c.invocations))*int64(unsafe.Sizeof(contextTurnLog{})) +
			sliceMemory(c.requests) + int64(len(c.requests))*int64(unsafe.Sizeof(contextRequest{})) +
			sliceMemory(c.notes) + sliceMemory(c.reads) + sliceMemory(c.compactions) + sliceMemory(c.fallbacks) +
			sliceMemory(c.questions) + sliceMemory(c.subscription) + sliceMemory(c.policies) + mapMemory(c.boundaries) +
			mapMemory(c.turns) + mapMemory(c.internalTurns) + mapMemory(c.streams) + mapMemory(c.childStarts)
	}
	previous := n.bytes
	n.bytes = next
	return next - previous
}

// The metrics' immediate storage; the caller counts the struct itself.
func (m *sessionMetrics) estimatedRetainedBytes() int64 {
	return sliceMemory(m.work.Requests) + sliceMemory(m.work.Attempts) + sliceMemory(m.work.Judgments) + sliceMemory(m.work.Decisions) + sliceMemory(m.work.Delays) + mapMemory(m.work.byOp) + mapMemory(m.work.byHandle) + mapMemory(m.work.open) + sliceMemory(m.roles.Periods) + mapMemory(m.roles.turns) + sliceMemory(m.requests) + sliceMemory(m.waitSpans) + mapMemory(m.starts) + mapMemory(m.reviews) + mapMemory(m.times)
}

// The frozen node's immediate storage, as for a live projection. Results
// share nested rows and maps, which are not counted.
func (f *frozenNode) estimatedRetainedBytes() int64 {
	return int64(unsafe.Sizeof(*f)+unsafe.Sizeof(*f.metrics)) + f.metrics.estimatedRetainedBytes() +
		sliceMemory(f.errors) + sliceMemory(f.providerOK) + sliceMemory(f.subscription) + mapMemory(f.routing) +
		sliceMemory(f.tools) + sliceMemory(f.usageSamples) + sliceMemory(f.calls) + mapMemory(f.startStrategies) +
		sliceMemory(f.context.Requests) + sliceMemory(f.context.Boundaries)
}
