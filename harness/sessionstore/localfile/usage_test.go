package localfile

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestReadUsageCommittedErrorsAndTail(t *testing.T) {
	s, err := New(t.TempDir())
	mustCheckpoint(t, err)
	ctx := t.Context()
	const id = "usage-torn"
	path := s.sessionPath(id)
	var cursor UsageCursor
	resets, visits := 0, 0
	read := func(ctx context.Context) (int64, error) {
		var n int64
		var err error
		cursor, n, err = s.ReadUsage(ctx, id, cursor, func() { resets++ }, func(UsageRecord) { visits++ })
		return n, err
	}
	check := func(wantN int64, wantErr bool) {
		t.Helper()
		if n, err := read(ctx); n != wantN || (err != nil) != wantErr {
			t.Fatalf("read: %d, %v, want %d bytes, error=%v", n, err, wantN, wantErr)
		}
	}
	mustCheckpoint(t, os.WriteFile(path, []byte(`{"type":"session"`), 0600))
	check(17, true)
	check(0, true)
	_, err = s.Create(ctx, id)
	mustCheckpoint(t, err)
	info, err := os.Stat(path)
	mustCheckpoint(t, err)
	check(info.Size(), false)
	appendAnalysisBytes(t, path, []byte("{\n"))
	check(2, true)
	check(0, true)
	mustCheckpoint(t, os.Truncate(path, info.Size()))
	check(info.Size(), false)
	appendAnalysisBytes(t, path, []byte(`{"type":`))
	check(8, false)
	check(0, false)
	appendAnalysisBytes(t, path, []byte(`"item","data":{"Item":{"Kind":"fork","Data":{}}}}`+"\n"))
	updated, err := os.Stat(path)
	mustCheckpoint(t, err)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if n, err := read(cancelled); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read = %d, %v", n, err)
	}
	check(updated.Size()-info.Size(), false)
	check(0, false)
	if resets != 3 || visits != 1 {
		t.Fatalf("resets=%d visits=%d, want 3 / 1", resets, visits)
	}
	if n, err := s.ReplayUsage(ctx, id, cursor, func(r UsageRecord) { t.Fatalf("replayed pre-fork record %+v", r) }); n != 0 || err != nil {
		t.Fatalf("empty owned prefix = %d, %v", n, err)
	}
}

func TestReadUsageReplaysOnlyItsCommittedSnapshot(t *testing.T) {
	s, err := New(t.TempDir())
	mustCheckpoint(t, err)
	ctx := t.Context()
	const id = "usage-snapshot"
	_, err = s.Create(ctx, id)
	mustCheckpoint(t, err)
	write := func(kind string) {
		mustCheckpoint(t, s.AppendHostRecord(ctx, id, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{Kind: kind}}))
	}
	write("first")
	cursor, n, err := s.ReadUsage(ctx, id, UsageCursor{}, nil, func(UsageRecord) {})
	mustCheckpoint(t, err)
	write("second")
	var rows []string
	got, err := s.ReplayUsage(ctx, id, cursor, func(r UsageRecord) {
		if r.Host != nil {
			rows = append(rows, r.Host.Activity.Kind)
		}
	})
	mustCheckpoint(t, err)
	if got != n || len(rows) != 1 || rows[0] != "first" {
		t.Fatalf("replay bytes=%d rows=%v; original prefix = %d", got, rows, n)
	}
}
