package localfile

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func TestRecordQueryMatchesReplayAcrossForkAndFixedPrefix(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	store, err := New(dir)
	check(err)
	const parent, fork = session.ID("query-parent"), session.ID("query-fork")
	const first, next = session.TurnID("first"), session.TurnID("next")
	op := func(id operation.ID, state string) operation.Operation {
		return operation.Operation{ID: id, Type: operation.TypeValue, Version: operation.VersionValue, Status: operation.StatusCompleted, State: []byte(state)}
	}
	receipt := func(turn session.TurnID, ops ...operation.Operation) sessionstore.ToolCallStatus {
		var ids []operation.ID
		for _, op := range ops {
			ids = append(ids, op.ID)
		}
		return sessionstore.ToolCallStatus{TurnID: turn, CallID: "call", Status: tool.CallStatus{WaitingFor: ids}, Operations: ops}
	}
	_, err = store.Create(ctx, parent)
	check(err)
	check(store.AppendTurn(ctx, parent, session.Turn{ID: first, Type: session.TurnRegular}))
	check(store.AppendToolCallStatus(ctx, parent, receipt(first, op("inherited", `{"Value":0}`))))
	_, err = store.Fork(ctx, fork, parent, first)
	check(err)
	check(store.AppendTurn(ctx, fork, session.Turn{ID: next, PreviousTurnID: first, Type: session.TurnRegular}))
	firstOp, secondOp, thirdOp := op("first", `{"Value":1}`), op("second", `{"Value":2}`), op("third", `{"Value":3}`)
	check(store.AppendToolCallStatus(ctx, fork, receipt(next, firstOp, secondOp, thirdOp)))
	// A repeat is present in Item history, not part of the operation index.
	check(store.AppendToolCallStatus(ctx, fork, receipt(next, op("repeat-only", `{"Value":99}`))))
	secondOp.State = []byte(`{"Value":20}`)
	second, err := store.SaveOperationRecorded(ctx, fork, secondOp)
	check(err)
	check(store.AppendInput(ctx, fork, inbox.Input{Kind: inbox.InputExternal, ID: "one", Payload: []byte(`"after second"`)}))
	firstOp.State = []byte(`{"Value":10}`)
	firstCheckpoint, err := store.SaveOperationRecorded(ctx, fork, firstOp)
	check(err)

	path, err := store.ResolveSessionPath(fork)
	check(err)
	clean, err := os.ReadFile(path)
	check(err)
	// Exercise a timestamp-less legacy checkpoint and an incomplete tail.
	legacy, err := encodeRecord(recordOperation, operationRecord{Operation: secondOp})
	check(err)
	check(os.WriteFile(path, append(append(slices.Clone(clean), legacy...), []byte(`{"type":"item"`)...), 0600))
	reader, err := New(dir) // independent of the writer/cache
	check(err)
	full, err := reader.ReadRecordLog(ctx, fork)
	check(err)
	view, err := reader.OpenRecordQuery(ctx, fork)
	check(err)
	defer view.Close()
	var itemCount int
	check(view.WalkItems(ctx, func(time.Time) bool { return true }, func(item sessionstore.Item, raw []byte) error {
		itemCount++
		if want := full.Items[item.Sequence-1]; !reflect.DeepEqual(item, want) || !bytes.Equal(raw, full.RawItem(item.Sequence)) {
			t.Fatalf("item %d differs from replay: got %+v, want %+v", item.Sequence, item, want)
		}
		return nil
	}))
	if itemCount != 7 {
		t.Fatalf("walked %d items, want 7", itemCount)
	}
	var order []operation.ID
	check(view.WalkOperations(ctx, func(operation.ID, operation.Type, operation.Status, time.Time) bool { return true }, func(op operation.Operation, at time.Time) error {
		if want := full.Operations[len(order)]; !reflect.DeepEqual(op, want) || !at.Equal(full.OperationTime(len(order))) {
			t.Fatalf("operation %d differs from replay: got %+v at %v, want %+v", len(order), op, at, want)
		}
		order = append(order, op.ID)
		return nil
	}))
	if !slices.Equal(order, []operation.ID{"first", "second", "third"}) {
		t.Fatalf("latest operation order = %v", order)
	}
	for _, id := range []operation.ID{"inherited", "repeat-only"} {
		if _, err := view.Operation(id); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("unexpected indexed operation %s: %v", id, err)
		}
	}
	var evidence []OperationEvidence
	check(full.WalkOperationEvidence(func(e OperationEvidence) error {
		evidence = append(evidence, e)
		return nil
	}))
	var checkpoints []record.Locator
	check(view.WalkCheckpoints(ctx, func(a record.Address, _ operation.Type, at time.Time, raw *io.SectionReader) error {
		data, err := io.ReadAll(raw)
		check(err)
		want := evidence[len(checkpoints)]
		if a != want.Address || !at.Equal(want.At) || !bytes.Equal(data, want.Bytes) {
			t.Fatalf("checkpoint %d differs from replay: got %v at %v", len(checkpoints), a, at)
		}
		checkpoints = append(checkpoints, a.Locator())
		return nil
	}))
	if want := []record.Locator{second, firstCheckpoint, (record.Address{Session: string(fork), Kind: record.OperationCheckpoint, Operation: "second", Offset: int64(len(clean))}).Locator()}; !slices.Equal(checkpoints, want) {
		t.Fatalf("checkpoint order = %v, want %v", checkpoints, want)
	}
	a, err := firstCheckpoint.Address()
	check(err)
	if _, err := view.RawOperation("wrong", a.Offset); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("wrong ID at checkpoint offset", err)
	}
	if _, err := view.RawOperation(firstOp.ID, a.Offset+1); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatal("offset inside a checkpoint lost the boundary error", err)
	}
	if _, err := view.RawOperation(firstOp.ID, int64(len(clean)+len(legacy))); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatal("incomplete tail included in checkpoint boundaries", err)
	}
	for _, slot := range []string{"state", "children", "plan"} {
		got, err := view.ContextIndex(slot)
		check(err)
		want, err := full.ContextIndex(slot)
		check(err)
		if !bytes.Equal(got, want) {
			t.Fatalf("context index %s differs from replay", slot)
		}
	}
	// Later appends do not change an already-open query boundary.
	check(os.Truncate(path, int64(len(clean)+len(legacy))))
	check(reader.AppendInput(ctx, fork, inbox.Input{Kind: inbox.InputExternal, ID: "later", Payload: []byte(`"new tail"`)}))
	if _, _, err := view.Item(sessionstore.Sequence(itemCount + 1)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("open query included a later append", err)
	}
}
