package host

import (
	"sync"
	"sync/atomic"
	"time"
)

// MemorySnapshot contains counts and sizes, never Session IDs or record data.
// Its sections are independently sampled rather than a single global transaction.
type MemorySnapshot struct {
	Sessions       SessionMemorySnapshot        `json:"sessions"`
	ChildReadCache ChildReadCacheMemorySnapshot `json:"child_read_cache"`
	Analysis       AnalysisMemorySnapshot       `json:"analysis"`
	Subscriptions  SubscriptionMemoryStats      `json:"subscriptions"`
	// LongestLockNS is the maximum hold time of the dedicated aggregate
	// Session mutex on the diagnostic read path, excluding acquisition wait.
	// No Session, viewer cache or analysis projection locks are taken.
	LongestLockNS int64 `json:"longest_lock_ns"`
}

// SessionMemorySnapshot counts only Sessions in this Host's ownership map.
// Running includes idle Sessions; Stopped excludes Failed. Items and Operations
// count the resident transcript tail and unfinished checkpoints, not disk
// records. States and StateBytes describe those resident Operation States.
// ObservationBytes counts compressed, abbreviated viewer pages.
type SessionMemorySnapshot struct {
	Running          int64 `json:"running"`
	Stopped          int64 `json:"stopped"`
	Failed           int64 `json:"failed"`
	Items            int64 `json:"items"`
	Operations       int64 `json:"operations"`
	States           int64 `json:"states"`
	StateBytes       int64 `json:"state_bytes"`
	Submissions      int64 `json:"submissions"`
	ObservationBytes int64 `json:"observation_bytes,omitempty"`
}

type sessionMemory struct {
	mu            sync.Mutex
	totals        SessionMemorySnapshot
	longestLockNS int64
}

func (m *sessionMemory) replace(before, after SessionMemorySnapshot) {
	if before == after {
		return
	}
	m.mu.Lock()
	m.totals.Running += after.Running - before.Running
	m.totals.Stopped += after.Stopped - before.Stopped
	m.totals.Failed += after.Failed - before.Failed
	m.totals.Items += after.Items - before.Items
	m.totals.Operations += after.Operations - before.Operations
	m.totals.States += after.States - before.States
	m.totals.StateBytes += after.StateBytes - before.StateBytes
	m.totals.Submissions += after.Submissions - before.Submissions
	m.totals.ObservationBytes += after.ObservationBytes - before.ObservationBytes
	m.mu.Unlock()
}

// Caller holds s.mu when s is published. Restore uses these same mutation
// paths before attaching the completed Session to Host accounting.
func (s *Session) publishMemory() {
	if s.memoryOwner == nil || s.evicted {
		return
	}
	next := SessionMemorySnapshot{
		Items: int64(len(s.items)), Operations: int64(len(s.operations)),
		States: s.memoryStates, StateBytes: s.memoryStateBytes,
		Submissions:      int64(len(s.submissions)),
		ObservationBytes: int64(s.observationCache.bytes),
	}
	switch {
	case s.running:
		next.Running = 1
	case s.err != nil:
		next.Failed = 1
	default:
		next.Stopped = 1
	}
	s.memoryOwner.replace(s.memoryPublished, next)
	s.memoryPublished = next
}

// Caller holds h.mu. The Session lock serializes any live writes with the
// membership change; the diagnostic reader never takes either lock.
func (h *Host) trackSessionMemory(s *Session, track bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if track {
		s.memoryOwner = &h.sessionMemory
		s.publishMemory()
		return
	}
	h.sessionMemory.replace(s.memoryPublished, SessionMemorySnapshot{})
	s.memoryOwner = nil
	s.memoryPublished = SessionMemorySnapshot{}
}

// ChildReadCacheMemorySnapshot separates stored mode from requested mode:
// Entries/EstimatedBytes use the stored mode, and Hits/Misses/ReadBytes use
// the requested mode (e.g. a history entry may serve a subscription hit).
type ChildReadCacheMemorySnapshot struct {
	Subscription           ChildReadModeMemorySnapshot `json:"subscription"`
	History                ChildReadModeMemorySnapshot `json:"history"`
	OperationReinterpreted uint64                      `json:"operation_reinterpreted"`
}

type ChildReadModeMemorySnapshot struct {
	Entries        int64  `json:"entries"`
	EstimatedBytes int64  `json:"estimated_bytes"`
	Hits           uint64 `json:"hits"`
	Misses         uint64 `json:"misses"`
	ReadBytes      uint64 `json:"read_bytes"`
	// Archived children projected from the summary beside their records
	// instead of read, and summaries kept (subscription mode only).
	SummaryReads  uint64 `json:"summary_reads"`
	SummaryWrites uint64 `json:"summary_writes"`
}

type ChildReadCacheMetrics struct {
	subscription, history  ChildReadModeMetrics
	operationReinterpreted atomic.Uint64
}

type ChildReadModeMetrics struct {
	entries, estimatedBytes     atomic.Int64
	hits, misses, readBytes     atomic.Uint64
	summaryReads, summaryWrites atomic.Uint64
}

func (m *ChildReadCacheMetrics) Subscription() *ChildReadModeMetrics { return &m.subscription }
func (m *ChildReadCacheMetrics) History() *ChildReadModeMetrics      { return &m.history }
func (m *ChildReadCacheMetrics) Reinterpreted(n uint64)              { m.operationReinterpreted.Add(n) }

func (m *ChildReadModeMetrics) ObserveEntries(delta, bytes int64) {
	m.entries.Add(delta)
	m.estimatedBytes.Add(bytes)
}
func (m *ChildReadModeMetrics) Hit()            { m.hits.Add(1) }
func (m *ChildReadModeMetrics) Miss()           { m.misses.Add(1) }
func (m *ChildReadModeMetrics) Read(n int64)    { m.readBytes.Add(uint64(n)) }
func (m *ChildReadModeMetrics) SummaryRead()    { m.summaryReads.Add(1) }
func (m *ChildReadModeMetrics) SummaryWritten() { m.summaryWrites.Add(1) }
func (m *ChildReadModeMetrics) snapshot() ChildReadModeMemorySnapshot {
	return ChildReadModeMemorySnapshot{
		Entries: m.entries.Load(), EstimatedBytes: m.estimatedBytes.Load(),
		Hits: m.hits.Load(), Misses: m.misses.Load(), ReadBytes: m.readBytes.Load(),
		SummaryReads: m.summaryReads.Load(), SummaryWrites: m.summaryWrites.Load(),
	}
}

// AnalysisMemorySnapshot counts persistent root/node projections and log I/O
// (including lookahead and export reads), not ephemeral report objects.
type AnalysisMemorySnapshot struct {
	Roots          int64  `json:"roots"`
	Nodes          int64  `json:"nodes"`
	ReadBytes      uint64 `json:"read_bytes"`
	EstimatedBytes int64  `json:"estimated_bytes"`
	// Records whose bytes were read, and archived children projected from or
	// kept as analysis summaries instead.
	RecordReads   int64 `json:"record_reads"`
	SummaryReads  int64 `json:"summary_reads"`
	SummaryWrites int64 `json:"summary_writes"`
}

type AnalysisMemoryMetrics struct {
	roots, nodes, estimatedBytes             atomic.Int64
	readBytes                                atomic.Uint64
	recordReads, summaryReads, summaryWrites atomic.Int64
}

func (m *AnalysisMemoryMetrics) AddRoot(bytes int64) {
	m.roots.Add(1)
	m.estimatedBytes.Add(bytes)
}
func (m *AnalysisMemoryMetrics) ObserveNodes(delta, bytes int64) {
	m.nodes.Add(delta)
	m.estimatedBytes.Add(bytes)
}
func (m *AnalysisMemoryMetrics) Read(n int64) { m.readBytes.Add(uint64(n)) }
func (m *AnalysisMemoryMetrics) Summaries(records, read, written int64) {
	m.recordReads.Add(records)
	m.summaryReads.Add(read)
	m.summaryWrites.Add(written)
}

func (h *Host) ChildReadCacheMetrics() *ChildReadCacheMetrics { return &h.childReadMemory }
func (h *Host) AnalysisMemoryMetrics() *AnalysisMemoryMetrics { return &h.analysisMemory }

// MemorySnapshot snapshots only the scalar accounting maintained at write/read
// sites. The cost does not depend on the number or size of cached records.
func (h *Host) MemorySnapshot() MemorySnapshot {
	m := &h.sessionMemory
	m.mu.Lock()
	held := time.Now()
	sessions := m.totals
	m.longestLockNS = max(m.longestLockNS, time.Since(held).Nanoseconds())
	longest := m.longestLockNS
	m.mu.Unlock()
	return MemorySnapshot{
		Sessions: sessions,
		ChildReadCache: ChildReadCacheMemorySnapshot{
			Subscription: h.childReadMemory.subscription.snapshot(), History: h.childReadMemory.history.snapshot(),
			OperationReinterpreted: h.childReadMemory.operationReinterpreted.Load(),
		},
		Analysis: AnalysisMemorySnapshot{
			Roots: h.analysisMemory.roots.Load(), Nodes: h.analysisMemory.nodes.Load(),
			ReadBytes: h.analysisMemory.readBytes.Load(), EstimatedBytes: h.analysisMemory.estimatedBytes.Load(),
			RecordReads: h.analysisMemory.recordReads.Load(), SummaryReads: h.analysisMemory.summaryReads.Load(),
			SummaryWrites: h.analysisMemory.summaryWrites.Load(),
		},
		Subscriptions: h.SubscriptionMemorySnapshot(),
		LongestLockNS: longest,
	}
}
