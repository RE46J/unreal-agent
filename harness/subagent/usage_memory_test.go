package subagent

import (
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

func TestUsageMemoryTracksRetainedSamplesAndReadBytesByPurpose(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := localfile.New(dir)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(err)
	const root, missing = session.ID("synthetic-root"), session.ID("synthetic-missing")
	_, err = store.Create(ctx, root)
	must(err)
	must(store.AppendTurn(ctx, root, session.Turn{ID: "turn", Type: session.TurnRegular}))
	for _, id := range []string{"turn/stream/1", "turn/stream/2", "turn/stream/2"} {
		must(store.AppendHostRecord(ctx, root, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity,
			Activity: &llm.ActivityRecord{Kind: "claude_stream", ID: id, Reason: `{"event":"message_start"}`}}))
	}
	logSize := func() int64 {
		t.Helper()
		info, err := store.StatSession(root)
		must(err)
		return info.Size()
	}
	reader, err := OpenUsageReader(dir)
	must(err)
	defer runtime.KeepAlive(reader)
	before := UsageMemorySnapshot()
	firstSize := logSize()
	_, err = reader.Read(ctx, root, time.Now(), time.Hour)
	must(err)
	first := reader.MemorySnapshot()
	if first.Nodes != 1 || first.Samples != 2 || first.BytesRead != (UsageReadBytes{Report: firstSize}) {
		t.Fatalf("first report = %+v, want 1 node, 2 pending samples and %d report bytes", first, firstSize)
	}
	_, err = reader.Read(ctx, root, time.Now(), time.Hour)
	must(err)
	unchanged := reader.MemorySnapshot()
	if unchanged.BytesRead != first.BytesRead || unchanged.Samples != first.Samples {
		t.Fatalf("unmodified log was read again: first=%+v next=%+v", first, unchanged)
	}
	must(store.AppendModelResponse(ctx, root, sessionstore.ModelResponse{TurnID: "turn", Response: llm.Response{ID: "response", Provider: "claude", Stop: llm.StopComplete}}))
	secondSize := logSize()
	calls, err := reader.tally(ctx, root, "")
	must(err)
	second := reader.MemorySnapshot()
	if calls.count != 2 || second.Samples != 1 || second.BytesRead != (UsageReadBytes{Report: firstSize, Budget: secondSize - firstSize}) {
		t.Fatalf("after response = %+v, calls=%d; want 1 sample for 2 calls and %d budget bytes", second, calls.count, secondSize-firstSize)
	}
	if reader.hasQueuedDescendant(ctx, missing) {
		t.Fatal("missing node cannot have queued children")
	}
	path, err := store.ResolveSessionPath(root)
	must(err)
	log, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	must(err)
	tail, err := log.WriteString(`{"type":`)
	must(err)
	must(log.Close())
	for range 2 {
		if _, err := reader.isQueued(ctx, root, "no-operation", usageQueue); err != nil {
			t.Fatal(err)
		}
	}
	third := reader.MemorySnapshot()
	if third.Nodes != 2 || third.Samples != 1 || third.BytesRead.Queue != int64(tail) || third.BytesRead.Restart != 0 {
		t.Fatalf("after missing node and incomplete tail = %+v; want 2 nodes, 1 sample, %d queue bytes and no restart bytes", third, tail)
	}
	// Truncating the known inode forces a reset; the now-empty log cannot
	// project a sample. The gauges reflect discarded samples even on error.
	must(os.Truncate(path, 0))
	if _, err := reader.Read(ctx, root, time.Now(), time.Hour); err == nil {
		t.Fatal("truncated log unexpectedly accepted")
	}
	if reset := reader.MemorySnapshot(); reset.Nodes != 2 || reset.Samples != 0 || reset.BytesRead != third.BytesRead {
		t.Fatalf("after truncation = %+v, want unchanged bytes/nodes and zero samples", reset)
	}
	after := UsageMemorySnapshot()
	if after.BytesRead.Report-before.BytesRead.Report != firstSize || after.BytesRead.Budget-before.BytesRead.Budget != secondSize-firstSize || after.BytesRead.Queue-before.BytesRead.Queue != int64(tail) {
		t.Fatalf("process bytes before=%+v after=%+v, reader=%+v", before, after, third)
	}
}
