package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"runtime/pprof"
	"sync/atomic"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
)

type heapProfileRole string

const (
	heapRoleOther heapProfileRole = "other"
	heapRoleHost  heapProfileRole = "host"
	heapRoleTUI   heapProfileRole = "tui"
)

type heapProfileContextKey struct{}

type heapProfileSource struct {
	role    heapProfileRole
	collect func(*heapProfileSidecar)
}

type heapProfileDiagnostics struct {
	started time.Time
	source  atomic.Pointer[heapProfileSource]
}

func withHeapProfileDiagnostics(ctx context.Context) context.Context {
	return context.WithValue(ctx, heapProfileContextKey{}, &heapProfileDiagnostics{started: time.Now()})
}

func getHeapProfileDiagnostics(ctx context.Context) *heapProfileDiagnostics {
	d, _ := ctx.Value(heapProfileContextKey{}).(*heapProfileDiagnostics)
	return d
}

func setHeapProfileSource(ctx context.Context, role heapProfileRole, collect func(*heapProfileSidecar)) {
	if d := getHeapProfileDiagnostics(ctx); d != nil {
		d.source.Store(&heapProfileSource{role: role, collect: collect})
	}
}

func profileTUIClient(ctx context.Context, client *gateway.Client) {
	if getHeapProfileDiagnostics(ctx) != nil {
		setHeapProfileSource(ctx, heapRoleTUI, nil)
		client.EnableDecoderMemory()
	}
}

// Deliberately allowlist the fields written to a sidecar. In particular, never
// marshal argv, build settings (which may include paths), or a Session/View.
type heapProfileSidecar struct {
	Timestamp     time.Time       `json:"timestamp"`
	PID           int             `json:"pid"`
	Role          heapProfileRole `json:"role"`
	Build         string          `json:"build"`
	BuildModified bool            `json:"build_modified"`
	UptimeNS      int64           `json:"uptime_ns"`

	processMemoryStats
	MemStats       heapMemStats     `json:"mem_stats"`
	RuntimeMetrics heapRuntimeStats `json:"runtime_metrics"`
	Goroutines     int              `json:"goroutines"`

	SnapshotNS    int64               `json:"snapshot_ns"`
	LongestLockNS int64               `json:"longest_lock_ns"`
	Host          *heapHostStats      `json:"host,omitempty"`
	TUI           *tui.MemorySnapshot `json:"tui,omitempty"`
}

type heapHostStats struct {
	host.MemorySnapshot
	Gateway gateway.FrameMemoryStats  `json:"gateway"`
	Usage   subagent.UsageMemoryStats `json:"usage"`
}

type processMemoryStats struct {
	RSSBytes   *uint64            `json:"rss_bytes,omitempty"`
	PSSBytes   *uint64            `json:"pss_bytes,omitempty"`
	VmHWMBytes *uint64            `json:"vm_hwm_bytes,omitempty"`
	Cgroup     *cgroupMemoryStats `json:"cgroup,omitempty"`
	FDCount    *int               `json:"fd_count,omitempty"`
}

type cgroupMemoryStats struct {
	CurrentBytes *uint64 `json:"current_bytes,omitempty"`
	MaxBytes     *uint64 `json:"max_bytes,omitempty"`
	Unlimited    bool    `json:"unlimited,omitempty"`
}

type heapMemStats struct {
	HeapAlloc    uint64 `json:"heap_alloc"`
	HeapInuse    uint64 `json:"heap_inuse"`
	HeapIdle     uint64 `json:"heap_idle"`
	HeapReleased uint64 `json:"heap_released"`
	Sys          uint64 `json:"sys"`
	StackInuse   uint64 `json:"stack_inuse"`
	TotalAlloc   uint64 `json:"total_alloc"`
	NumGC        uint32 `json:"num_gc"`
	NextGC       uint64 `json:"next_gc"`
}

type heapRuntimeStats struct {
	HeapLiveBytes     uint64  `json:"heap_live_bytes"`
	HeapGoalBytes     uint64  `json:"heap_goal_bytes"`
	GOGCPercent       uint64  `json:"gogc_percent"`
	GOMEMLIMITBytes   uint64  `json:"gomemlimit_bytes"`
	GCCPUSeconds      float64 `json:"gc_cpu_seconds"`
	NonIdleCPUSeconds float64 `json:"non_idle_cpu_seconds"`
}

func readHeapRuntimeStats() heapRuntimeStats {
	samples := [...]metrics.Sample{
		{Name: "/gc/heap/live:bytes"},
		{Name: "/gc/heap/goal:bytes"},
		{Name: "/gc/gogc:percent"},
		{Name: "/gc/gomemlimit:bytes"},
		{Name: "/cpu/classes/gc/total:cpu-seconds"},
		{Name: "/cpu/classes/total:cpu-seconds"},
		{Name: "/cpu/classes/idle:cpu-seconds"},
	}
	metrics.Read(samples[:])
	return heapRuntimeStats{
		HeapLiveBytes: samples[0].Value.Uint64(), HeapGoalBytes: samples[1].Value.Uint64(),
		GOGCPercent: samples[2].Value.Uint64(), GOMEMLIMITBytes: samples[3].Value.Uint64(),
		GCCPUSeconds: samples[4].Value.Float64(),
		// The runtime documents these CPU counters as estimates comparable to
		// other /cpu/classes metrics, not to OS process CPU time.
		NonIdleCPUSeconds: max(0, samples[5].Value.Float64()-samples[6].Value.Float64()),
	}
}

func heapProfileBuildModified() bool {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.modified" {
				return setting.Value == "true"
			}
		}
	}
	return false
}

func (d *heapProfileDiagnostics) write(dir string, received time.Time) error {
	source := d.source.Load()
	sidecar := heapProfileSidecar{
		Timestamp: received.UTC(), PID: os.Getpid(), Role: heapRoleOther,
		Build: buildfeatures.Version(""), BuildModified: heapProfileBuildModified(), UptimeNS: received.Sub(d.started).Nanoseconds(),
		Goroutines: runtime.NumGoroutine(), RuntimeMetrics: readHeapRuntimeStats(),
		processMemoryStats: readProcessMemoryStats(),
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	sidecar.MemStats = heapMemStats{
		HeapAlloc: m.HeapAlloc, HeapInuse: m.HeapInuse, HeapIdle: m.HeapIdle, HeapReleased: m.HeapReleased,
		Sys: m.Sys, StackInuse: m.StackInuse, TotalAlloc: m.TotalAlloc, NumGC: m.NumGC, NextGC: m.NextGC,
	}

	// Keep the existing name, seconds resolution, private mode, and exclusive
	// creation. Do not force a GC: heap samples retain their previous meaning.
	stem := filepath.Join(dir, fmt.Sprintf("unreal-host-heap-%d-%s", sidecar.PID, sidecar.Timestamp.Format("20060102T150405Z")))
	f, err := os.OpenFile(stem+".pprof", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = pprof.Lookup("heap").WriteTo(f, 0)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}

	// A diagnostic waiting for an existing Host/TUI lock must not block the
	// original profile from being written. Publish only after the complete JSON.
	if source != nil {
		sidecar.Role = source.role
		if source.collect != nil {
			snapshotStart := time.Now()
			source.collect(&sidecar)
			sidecar.SnapshotNS = time.Since(snapshotStart).Nanoseconds()
		}
	}
	return publishHeapSidecar(stem+".json", sidecar)
}

func publishHeapSidecar(path string, sidecar heapProfileSidecar) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".unreal-heap-sidecar-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(sidecar)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	// The matching O_EXCL pprof claims this stem. Rename publishes a complete
	// document and does not follow any pre-existing destination symlink.
	return os.Rename(f.Name(), path)
}
