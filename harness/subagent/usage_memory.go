package subagent

import (
	"runtime"
	"sync"
	"time"
)

// UsageMemoryStats contains counts only. BytesRead totals log bytes returned
// by the reader, including read-ahead and uncommitted tails, not disk I/O.
// Nodes counts every cached entry, including nodes whose records could not
// be opened; Samples counts retained response and pending Claude window samples.
type UsageMemoryStats struct {
	Nodes         int            `json:"nodes"`
	Samples       int            `json:"samples"`
	BytesRead     UsageReadBytes `json:"bytes_read"`
	LongestLockNS int64          `json:"longest_lock_ns"` // lock hold for this snapshot, excluding wait
}

// UsageReadBytes classifies cumulative log reads by caller purpose. Report
// includes both explicit ledger requests and periodic TUI spend polling.
type UsageReadBytes struct {
	Report       int64 `json:"report"`
	Budget       int64 `json:"budget"`
	Queue        int64 `json:"queue"`
	Restart      int64 `json:"restart"`
	ChildInspect int64 `json:"child_inspect"`
}

type usagePurpose uint8

const (
	usageReport usagePurpose = iota
	usageBudget
	usageQueue
	usageRestart
	usageChildInspect
)

func (b *UsageReadBytes) add(purpose usagePurpose, bytes int64) {
	switch purpose {
	case usageReport:
		b.Report += bytes
	case usageBudget:
		b.Budget += bytes
	case usageQueue:
		b.Queue += bytes
	case usageRestart:
		b.Restart += bytes
	case usageChildInspect:
		b.ChildInspect += bytes
	}
}

// Detached from the reader: the cleanup argument must not retain its owner.
type usageRetention struct{ UsageMemoryStats }

var usageMemory struct {
	mu sync.Mutex
	UsageMemoryStats
}

func trackUsageReader(r *UsageReader) {
	runtime.AddCleanup(r, func(m *usageRetention) {
		usageMemory.mu.Lock()
		usageMemory.Nodes -= m.Nodes
		usageMemory.Samples -= m.Samples
		usageMemory.mu.Unlock()
	}, r.memory)
}

func (r *UsageReader) observeUsageRead(purpose usagePurpose, newNode bool, sampleDelta int, bytes int64) {
	if !newNode && sampleDelta == 0 && bytes == 0 {
		return
	}
	usageMemory.mu.Lock()
	if newNode {
		r.memory.Nodes++
		usageMemory.Nodes++
	}
	r.memory.Samples += sampleDelta
	usageMemory.Samples += sampleDelta
	r.memory.BytesRead.add(purpose, bytes)
	usageMemory.BytesRead.add(purpose, bytes)
	usageMemory.mu.Unlock()
	runtime.KeepAlive(r)
}

// MemorySnapshot copies one reader's counters without taking the lock used
// for reading and projecting logs. A nil reader has a zero snapshot.
func (r *UsageReader) MemorySnapshot() UsageMemoryStats {
	if r == nil || r.memory == nil {
		return UsageMemoryStats{}
	}
	usageMemory.mu.Lock()
	start := time.Now()
	result := r.memory.UsageMemoryStats
	result.LongestLockNS = time.Since(start).Nanoseconds()
	usageMemory.mu.Unlock()
	return result
}

// UsageMemorySnapshot sums all UsageReaders in the process without retaining
// or walking them. Gauges include unreachable readers until GC cleanup runs;
// the cumulative byte counts survive reader cleanup.
func UsageMemorySnapshot() UsageMemoryStats {
	usageMemory.mu.Lock()
	start := time.Now()
	result := usageMemory.UsageMemoryStats
	result.LongestLockNS = time.Since(start).Nanoseconds()
	usageMemory.mu.Unlock()
	return result
}
