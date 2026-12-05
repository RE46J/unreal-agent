//go:build unix

package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
)

func TestHeapProfileSIGUSR1(t *testing.T) {
	const childEnv = "UNREAL_HEAP_PROFILE_TEST_CHILD"
	if os.Getenv(childEnv) == "1" {
		ctx := withHeapProfileDiagnostics(t.Context())
		watchHeapProfileSignal(ctx)
		fmt.Fprintln(os.Stdout, "ready")
		// Hold an independent process with the real watcher and no Host, no
		// models, and no Session. The parent closes stdin after inspecting it.
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	dir := t.TempDir()
	const path = "/sentinel-workspace-83d2/private-config.json"
	const id = "sentinel-session-id-83d2"
	const marker = "sentinel-private-value-83d2"
	const body = "sentinel-transcript-text-83d2"
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHeapProfileSIGUSR1$", "--", path, id)
	cmd.Env = []string{childEnv + "=1", "TMPDIR=" + dir, "HEAP_TEST_CREDENTIAL=" + marker, "HEAP_TEST_TEXT=" + body}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil && !t.Failed() {
			t.Error(err)
		}
	}()
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() || scanner.Text() != "ready" {
		t.Fatalf("diagnostic child not ready: %q (%v)", scanner.Text(), scanner.Err())
	}
	sent := time.Now()
	if err := cmd.Process.Signal(syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	var sidecar string
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for sidecar == "" {
		select {
		case <-ctx.Done():
			t.Fatal("SIGUSR1 did not produce a JSON sidecar")
		case <-tick.C:
			paths, err := filepath.Glob(filepath.Join(dir, "unreal-host-heap-*.json"))
			if err != nil || len(paths) > 1 {
				t.Fatalf("sidecars = %v, %v", paths, err)
			}
			if len(paths) == 1 {
				sidecar = paths[0]
			}
		}
	}
	data, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{path, id, marker, body, dir} {
		if bytes.Contains(data, []byte(marker)) {
			t.Errorf("sidecar contains sensitive data %q", marker)
		}
	}
	var got heapProfileSidecar
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("published sidecar is not complete JSON: %v", err)
	}
	if got.Role != heapRoleOther || got.Host != nil || got.TUI != nil || got.PID != cmd.Process.Pid || got.UptimeNS <= 0 || got.Timestamp.Before(sent) || got.Timestamp.After(time.Now()) || got.Build != buildfeatures.Version("") || got.Goroutines <= 0 {
		t.Fatalf("invalid diagnostics identity: %+v", got)
	}
	if runtime.GOOS == "linux" && (got.RSSBytes == nil || *got.RSSBytes == 0 || got.VmHWMBytes == nil || *got.VmHWMBytes == 0 || got.FDCount == nil || *got.FDCount <= 0) {
		t.Fatalf("Linux RSS/VmHWM/fd missing: %+v", got.processMemoryStats)
	}
	if got.MemStats.HeapAlloc == 0 || got.MemStats.HeapInuse == 0 || got.MemStats.Sys == 0 || got.MemStats.StackInuse == 0 || got.RuntimeMetrics.HeapGoalBytes == 0 || got.RuntimeMetrics.GOMEMLIMITBytes == 0 {
		t.Fatalf("runtime counters not populated: %+v / %+v", got.MemStats, got.RuntimeMetrics)
	}
	assertHeapProfileJSONKeys(t, data, "timestamp pid role build build_modified uptime_ns goroutines snapshot_ns longest_lock_ns mem_stats runtime_metrics")
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil {
		t.Fatal(err)
	}
	assertHeapProfileJSONKeys(t, object["mem_stats"], "heap_alloc heap_inuse heap_idle heap_released sys stack_inuse total_alloc num_gc next_gc")
	assertHeapProfileJSONKeys(t, object["runtime_metrics"], "heap_live_bytes heap_goal_bytes gogc_percent gomemlimit_bytes gc_cpu_seconds non_idle_cpu_seconds")
	stem := fmt.Sprintf("unreal-host-heap-%d-%s", got.PID, got.Timestamp.Format("20060102T150405Z"))
	if filepath.Base(sidecar) != stem+".json" {
		t.Fatalf("sidecar filename = %q, want %q", sidecar, stem+".json")
	}
	profile := filepath.Join(dir, stem+".pprof")
	for _, path := range []string{profile, sidecar} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("private diagnostic file %q: %v, %v", path, info, err)
		}
	}
	f, err := os.Open(profile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	g, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if n, err := io.Copy(io.Discard, g); err != nil || n == 0 {
		t.Fatalf("incomplete heap pprof: %d bytes, %v", n, err)
	}
}

func assertHeapProfileJSONKeys(t *testing.T, data []byte, keys string) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for key := range strings.FieldsSeq(keys) {
		if _, ok := fields[key]; !ok {
			t.Errorf("missing diagnostic key %q", key)
		}
	}
}

func TestHeapProfileRolesAndExistingFiles(t *testing.T) {
	for _, role := range []heapProfileRole{heapRoleHost, heapRoleTUI} {
		t.Run(string(role), func(t *testing.T) {
			dir := t.TempDir()
			ctx := withHeapProfileDiagnostics(t.Context())
			d := getHeapProfileDiagnostics(ctx)
			collects := 0
			setHeapProfileSource(ctx, role, func(out *heapProfileSidecar) {
				collects++
				out.LongestLockNS = 23
				if role == heapRoleHost {
					out.Host = &heapHostStats{}
				} else {
					out.TUI = &tui.MemorySnapshot{}
				}
			})
			received := time.Now()
			if err := d.write(dir, received); err != nil {
				t.Fatal(err)
			}
			if err := d.write(dir, received); !os.IsExist(err) {
				t.Fatalf("duplicate profile write = %v, want exists error", err)
			}
			stem := fmt.Sprintf("unreal-host-heap-%d-%s", os.Getpid(), received.UTC().Format("20060102T150405Z"))
			data, err := os.ReadFile(filepath.Join(dir, stem+".json"))
			if err != nil {
				t.Fatal(err)
			}
			var got heapProfileSidecar
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if got.Role != role || got.LongestLockNS != 23 || got.SnapshotNS <= 0 || collects != 1 || (got.Host != nil) != (role == heapRoleHost) || (got.TUI != nil) != (role == heapRoleTUI) {
				t.Fatalf("sidecar = %+v, callback invoked %d times", got, collects)
			}
		})
	}
}
