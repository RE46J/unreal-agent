package localfile

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func TestReadSubscriptionRepeatedToolCallStatus(t *testing.T) {
	ctx := t.Context()
	store, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id session.ID = "repeated-tool-call-status"
	if _, err := store.Create(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendTurn(ctx, id, session.Turn{ID: "turn-1", Type: session.TurnRegular}); err != nil {
		t.Fatal(err)
	}
	initial := operation.Operation{ID: "remote-1", Type: operation.TypeRemoteJob, Version: operation.VersionRemoteJob, Status: operation.StatusReady}
	receipt := sessionstore.ToolCallStatus{
		TurnID: "turn-1", CallID: "call-1", Status: tool.CallStatus{WaitingFor: []operation.ID{initial.ID}},
		Operations: []operation.Operation{initial},
	}
	if err := store.AppendToolCallStatus(ctx, id, receipt); err != nil {
		t.Fatal(err)
	}
	var cursor SubscriptionCursor
	var got []operation.Operation
	read := func() (int64, bool, error) {
		return store.ReadSubscription(ctx, id, &cursor, func() { got = nil }, func(sessionstore.Item) {}, func(op operation.Operation) { got = append(got, op) })
	}
	if n, changed, err := read(); n == 0 || !changed || err != nil || !reflect.DeepEqual(got, []operation.Operation{initial}) {
		t.Fatalf("initial receipt: bytes=%d changed=%t Operations=%v err=%v", n, changed, got, err)
	}
	size := func() int64 {
		t.Helper()
		info, err := os.Stat(store.sessionPath(id))
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	before := size()
	checkpoint := initial
	checkpoint.Status = operation.StatusAwaiting
	if err := store.SaveOperation(ctx, id, checkpoint); err != nil {
		t.Fatal(err)
	}
	// Writer preserves the later snapshot of the same call without applying
	// it as a checkpoint or reinitializing its Operations.
	finalSnapshot := initial
	finalSnapshot.Status = operation.StatusCompleted
	receipt.Operations = []operation.Operation{finalSnapshot}
	if err := store.AppendToolCallStatus(ctx, id, receipt); err != nil {
		t.Fatal(err)
	}
	want := []operation.Operation{initial, checkpoint}
	if n, changed, err := read(); n != size()-before || !changed || err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("appended checkpoint and receipt: bytes=%d changed=%t Operations=%v err=%v", n, changed, got, err)
	}
	if n, changed, err := read(); n != 0 || changed || err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("unchanged prefix: bytes=%d changed=%t Operations=%v err=%v", n, changed, got, err)
	}

	// Track even a receipt that did not initialize any Operations.
	empty := sessionstore.ToolCallStatus{TurnID: "turn-1", CallID: "empty-first", Status: tool.CallStatus{Error: "tool failed"}}
	if err := store.AppendToolCallStatus(ctx, id, empty); err != nil {
		t.Fatal(err)
	}
	if _, _, err := read(); err != nil {
		t.Fatal(err)
	}
	before = size()
	empty.Operations = []operation.Operation{{ID: "must-not-initialize", Type: operation.TypeRemoteJob, Version: operation.VersionRemoteJob, Status: operation.StatusReady}}
	if err := store.AppendToolCallStatus(ctx, id, empty); err != nil {
		t.Fatal(err)
	}
	if n, changed, err := read(); n != size()-before || !changed || err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("repeated receipt after empty first receipt: bytes=%d changed=%t Operations=%v err=%v", n, changed, got, err)
	}

	// An attempted second initialization in a different call is not a replay
	// receipt and is still rejected, even when type and version are unchanged.
	receipt.CallID = "call-2"
	line, err := encodeRecord(recordItem, itemRecord{
		Item: sessionstore.Item{Sequence: cursor.sequence + 1, Kind: sessionstore.ItemToolCallStatus, RecordedAt: stateUpdatedAt,
			Data: sessionstore.ToolCallStatus{TurnID: receipt.TurnID, CallID: receipt.CallID, Status: receipt.Status}},
		Operations: receipt.Operations,
	})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(store.sessionPath(id), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(line)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	if n, changed, err := read(); n != int64(len(line)) || !changed || err == nil || !strings.Contains(err.Error(), "inconsistent remote Operation") || !reflect.DeepEqual(got, want) {
		t.Fatalf("duplicate initialization from distinct call: bytes=%d changed=%t Operations=%v err=%v", n, changed, got, err)
	}
}
