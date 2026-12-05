package analysis

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

func TestTreeReaderMemorySnapshotAppendAndExport(t *testing.T) {
	const root = session.ID("root")
	dir := t.TempDir()
	store, err := localfile.New(dir)
	checkTreeReaderFixture(t, err)
	header, err := store.Create(t.Context(), root)
	checkTreeReaderFixture(t, err)
	path := filepath.Join(dir, "root.session.jsonl")
	original, err := os.ReadFile(path)
	checkTreeReaderFixture(t, err)
	cfg := treeReaderConfig(t, dir, root, "start")
	treeReaderStart(t, store, cfg)
	treeReaderCreateChild(t, store, cfg.ChildID, cfg)
	var owner host.Host
	r := NewHostTreeReader(dir, &owner)
	read := func() host.AnalysisMemorySnapshot {
		t.Helper()
		_, err := r.Read(t.Context(), root, header.Session.CreatedAt, nil, nil)
		checkTreeReaderFixture(t, err)
		return owner.MemorySnapshot().Analysis
	}
	first := read()
	if first.Roots != 1 || first.Nodes != 2 || first.ReadBytes == 0 || first.EstimatedBytes <= rootMemoryBytes {
		t.Fatalf("initial counts: %+v", first)
	}
	if stable := read(); stable != first {
		t.Fatalf("unchanged committed logs caused diagnostic growth: %+v vs %+v", stable, first)
	}
	before, err := os.Stat(path)
	checkTreeReaderFixture(t, err)
	checkTreeReaderFixture(t, store.AppendHostRecord(t.Context(), root, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity,
		Activity: &llm.ActivityRecord{Kind: "claude_usage", Usage: &llm.Usage{Raw: []byte(`{"fixture":42}`)}}}))
	after, err := os.Stat(path)
	checkTreeReaderFixture(t, err)
	appended := read()
	if appended.EstimatedBytes <= first.EstimatedBytes || appended.Nodes != first.Nodes || appended.ReadBytes-first.ReadBytes != uint64(after.Size()-before.Size()) {
		t.Fatalf("append only bytes/retention: %+v vs %+v (file delta %d)", appended, first, after.Size()-before.Size())
	}
	_, err = r.ReadExport(t.Context(), root, header.Session.CreatedAt, nil, nil)
	checkTreeReaderFixture(t, err)
	exported := owner.MemorySnapshot().Analysis
	if exported.ReadBytes-appended.ReadBytes != uint64(after.Size()-before.Size()) || exported.EstimatedBytes != appended.EstimatedBytes {
		t.Fatalf("export bytes/retention: %+v vs %+v", exported, appended)
	}
	_, err = r.Read(t.Context(), cfg.ChildID, header.Session.CreatedAt, nil, nil)
	checkTreeReaderFixture(t, err)
	both := owner.MemorySnapshot().Analysis
	if both.Roots != 2 || both.Nodes != 3 || both.EstimatedBytes <= exported.EstimatedBytes {
		t.Fatalf("independent root missing: %+v", both)
	}
	checkTreeReaderFixture(t, os.WriteFile(path, original, 0o600))
	reset := read()
	t.Logf("initial analysis read=%d B; unchanged=0 B; append=%d B; export=%d B; estimated retained initial=%d B, two roots=%d B, after truncate=%d B",
		first.ReadBytes, appended.ReadBytes-first.ReadBytes, exported.ReadBytes-appended.ReadBytes, first.EstimatedBytes, both.EstimatedBytes, reset.EstimatedBytes)
	if reset.Roots != 2 || reset.Nodes != 2 || reset.EstimatedBytes >= both.EstimatedBytes || reset.ReadBytes-both.ReadBytes != uint64(len(original)) {
		t.Fatalf("replaced prefix retained stale node or counts: %+v vs %+v", reset, both)
	}
}
