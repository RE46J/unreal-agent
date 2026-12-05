package localfile

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func TestHistoryPrefixFreezesItemsAndLatestOperations(t *testing.T) {
	ctx := t.Context()
	s, id, _ := newRestoreFixture(t)
	intent, _ := contextJob(t, s, id, "intent", "fixture", "fixture", struct{}{})
	mustCheckpoint(t, s.AppendTurn(ctx, id, session.Turn{ID: "turn"}))
	first := validOperation("first", operation.StatusReady)
	second := validOperation("second", operation.StatusReady)
	status := sessionstore.ToolCallStatus{TurnID: "turn", CallID: "call",
		Status: tool.CallStatus{WaitingFor: []operation.ID{first.ID, second.ID}}, Operations: []operation.Operation{first, second}}
	mustCheckpoint(t, s.AppendToolCallStatus(ctx, id, status))
	first.Status = operation.StatusAwaiting
	first.State = jsontext.Value(`{"body":"` + strings.Repeat("old", 8000) + `"}`)
	mustCheckpoint(t, s.SaveOperation(ctx, id, first))
	_, want, _, err := s.ReadSnapshot(ctx, id)
	mustCheckpoint(t, err)
	old, err := s.OpenHistoryPrefix(ctx, id)
	mustCheckpoint(t, err)
	defer old.Close()
	if old.Last() != sessionstore.Sequence(len(want)) {
		t.Fatalf("boundary=%d want=%d", old.Last(), len(want))
	}

	// The Item boundary does not change on an Operation checkpoint. Both
	// versions of the same latest-operation lookup must remain usable.
	newFirst := first
	newFirst.Status, newFirst.State = operation.StatusCompleted, []byte(`{"body":"new"}`)
	mustCheckpoint(t, s.SaveOperation(ctx, id, newFirst))
	updated, err := s.OpenHistoryPrefix(ctx, id)
	mustCheckpoint(t, err)
	defer updated.Close()
	if updated.Last() != old.Last() {
		t.Fatal("standalone Operation advanced the Item cursor")
	}
	assertPrefixOperation(t, updated, newFirst)
	late, _ := contextJob(t, s, id, "late", "fixture", "fixture", struct{}{})
	read := make(chan error, 1)
	go func() {
		for range 10 {
			page, err := old.Items(ctx, 0, len(want))
			if err != nil || page.More || !reflect.DeepEqual(page.Items, want) {
				read <- fmt.Errorf("concurrent append changed captured Items: %v", err)
				return
			}
			op, ok, err := old.Operation(ctx, first.ID)
			if err != nil || !ok || !reflect.DeepEqual(op, first) {
				read <- fmt.Errorf("concurrent append changed captured Operation: present=%t err=%v", ok, err)
				return
			}
		}
		read <- nil
	}()
	for i := range 10 {
		mustCheckpoint(t, s.AppendInput(ctx, id, inbox.Input{ID: inbox.ID(fmt.Sprintf("after-%d", i)), Kind: inbox.InputExternal, Payload: []byte(`"later"`)}))
	}
	mustCheckpoint(t, <-read)

	for _, op := range []operation.Operation{intent, first, second} {
		assertPrefixOperation(t, old, op)
	}
	if _, ok, err := old.Operation(ctx, late.ID); ok || err != nil {
		t.Fatalf("old prefix found a later intent: present=%t err=%v", ok, err)
	}
	assertPrefixItems(t, old, want)
	page, err := old.Items(ctx, old.Last()+1, 1)
	if err != nil || page.More || len(page.Items) != 0 || page.NextAfter != old.Last()+1 {
		t.Fatalf("out-of-range page=%+v err=%v", page, err)
	}
	page, err = old.Items(ctx, 0, 1)
	mustCheckpoint(t, err)
	page.Items[0].Data.(inbox.Input).Payload[0] = '!'
	op, _, err := old.Operation(ctx, first.ID)
	mustCheckpoint(t, err)
	op.State[0] = '!'
	assertPrefixOperation(t, old, first)
	assertPrefixItems(t, old, want)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := old.Items(canceled, 0, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled page: %v", err)
	}
	mustCheckpoint(t, old.Close())
	mustCheckpoint(t, old.Close())
	if _, _, err := old.Operation(ctx, first.ID); !errors.Is(err, ErrRestoreViewClosed) {
		t.Fatalf("closed prefix: %v", err)
	}
	if old.file != nil || old.items != nil || old.operations != nil {
		t.Fatal("closed prefix retained positions or file")
	}
}

func TestHistoryReadBorrowsWriterPositionsAfterCheckpointRestore(t *testing.T) {
	ctx := t.Context()
	s, id, _ := newRestoreFixture(t)
	op, _ := contextJob(t, s, id, "intent", "fixture", "fixture", struct{}{})
	checkpointWriteHead(t, s, id)

	reopened, err := New(s.directory)
	mustCheckpoint(t, err)
	view, err := reopened.OpenCheckpointedRestoreView(ctx, id)
	mustCheckpoint(t, err)
	if view.index.savedSize == 0 {
		t.Fatal("fixture did not restore from a checkpoint")
	}
	items, _, err := view.Take(ctx, id)
	mustCheckpoint(t, err)
	cached, _ := reopened.cachedWriteState(id)
	prefix, err := reopened.OpenHistoryRead(ctx, id)
	mustCheckpoint(t, err)
	defer prefix.Close()
	if prefix.operations != nil || reflect.ValueOf(prefix.positions).UnsafePointer() != reflect.ValueOf(cached.head.operationPositions).UnsafePointer() ||
		&prefix.latest[0] != &cached.restoreIndex.operations[0] || &prefix.items[0] != &cached.restoreIndex.items[0] {
		t.Fatal("serialized reader copied the writer's positions")
	}
	assertPrefixItems(t, prefix, items)
	assertPrefixOperation(t, prefix, op)
	mustCheckpoint(t, prefix.Close())
	if prefix.file != nil || prefix.items != nil || prefix.positions != nil || prefix.latest != nil {
		t.Fatal("closed reader retained borrowed positions or file")
	}
	// No writer mutation is permitted before Close. A later open gets the
	// updated position, including standalone writes that do not add Items.
	op.Status, op.State = operation.StatusCompleted, []byte(`{"body":"after close"}`)
	mustCheckpoint(t, reopened.SaveOperation(ctx, id, op))
	later, err := reopened.OpenHistoryRead(ctx, id)
	mustCheckpoint(t, err)
	defer later.Close()
	assertPrefixOperation(t, later, op)
	if later.Last() != prefix.Last() {
		t.Fatal("standalone Operation advanced the Item cursor")
	}
}

func TestReadStoppedHistoryUsesCapturedBytesAndInode(t *testing.T) {
	ctx := t.Context()
	s, parent, _ := newRestoreFixture(t)
	inherited, _ := contextJob(t, s, parent, "inherited", "fixture", "fixture", struct{}{})
	mustCheckpoint(t, s.AppendTurn(ctx, parent, session.Turn{ID: "parent-turn"}))
	const id = session.ID("stopped-child")
	lease, err := s.AcquireWriter(id)
	mustCheckpoint(t, err)
	defer lease.Close()
	_, err = s.Fork(ctx, id, parent, "parent-turn")
	mustCheckpoint(t, err)
	owned, _ := contextJob(t, s, id, "owned", "fixture", "fixture", struct{}{})
	owned.Status, owned.State = operation.StatusCompleted, []byte(`{"body":"stopped"}`)
	mustCheckpoint(t, s.SaveOperation(ctx, id, owned))
	snapshot, wantItems, wantOps, err := s.ReadSnapshot(ctx, id)
	mustCheckpoint(t, err)
	size, err := s.CommittedRecordSize(ctx, id)
	mustCheckpoint(t, err)

	// First append only an Operation checkpoint, as a new generation can do
	// without changing the history Item sequence. Then add an Item as well.
	updated := owned
	updated.State = []byte(`{"body":"after stop"}`)
	mustCheckpoint(t, s.SaveOperation(ctx, id, updated))
	late, _ := contextJob(t, s, id, "late", "fixture", "fixture", struct{}{})
	reader, err := OpenExisting(s.directory)
	mustCheckpoint(t, err)
	items, ops, prefix, err := reader.ReadStoppedHistory(ctx, snapshot, size)
	mustCheckpoint(t, err)
	defer prefix.Close()
	legacyItems, legacyOps, err := reader.ReadSnapshotPrefix(ctx, snapshot, size)
	mustCheckpoint(t, err)
	if !reflect.DeepEqual(items, wantItems) || !reflect.DeepEqual(ops, wantOps) ||
		!reflect.DeepEqual(items, legacyItems) || !reflect.DeepEqual(ops, legacyOps) {
		t.Fatalf("stopped replay or compatibility boundary changed: items=%d/%d operations=%d/%d", len(items), len(wantItems), len(ops), len(wantOps))
	}
	if _, ok := reader.cachedWriteState(id); ok {
		t.Fatal("stopped history replay seeded a write head")
	}

	// Replacing the named record with a fork must not redirect open pages to
	// the new inode. The cached stopped reader owns the one it replayed.
	mustCheckpoint(t, s.AppendTurn(ctx, parent, session.Turn{ID: "replacement", PreviousTurnID: "parent-turn"}))
	_, err = s.Fork(ctx, id, parent, "replacement")
	mustCheckpoint(t, err)
	assertPrefixItems(t, prefix, wantItems)
	assertPrefixOperation(t, prefix, owned)
	for _, op := range []operation.Operation{inherited, late} {
		if _, ok, err := prefix.Operation(ctx, op.ID); ok || err != nil {
			t.Fatalf("stopped reader found inherited or later operation %s: present=%t err=%v", op.ID, ok, err)
		}
	}
	if _, _, current, err := reader.ReadStoppedHistory(ctx, snapshot, size); err == nil || current != nil {
		if current != nil {
			_ = current.Close()
		}
		t.Fatalf("old stopped boundary reopened on new fork: err=%v", err)
	}
}

func TestHistoryPrefixForkRestoreUsesOnlyOwnedOperations(t *testing.T) {
	ctx := t.Context()
	s, parent, _ := newRestoreFixture(t)
	inheritedIntent, _ := contextJob(t, s, parent, "inherited-intent", "fixture", "fixture", struct{}{})
	mustCheckpoint(t, s.AppendTurn(ctx, parent, session.Turn{ID: "parent-turn"}))
	inherited := validOperation("inherited-tool", operation.StatusReady)
	mustCheckpoint(t, s.AppendToolCallStatus(ctx, parent, sessionstore.ToolCallStatus{TurnID: "parent-turn", CallID: "call",
		Status: tool.CallStatus{WaitingFor: []operation.ID{inherited.ID}}, Operations: []operation.Operation{inherited}}))
	const child = session.ID("child")
	lease, err := s.AcquireWriter(child)
	mustCheckpoint(t, err)
	defer lease.Close()
	_, err = s.Fork(ctx, child, parent, "parent-turn")
	mustCheckpoint(t, err)
	fork, err := s.OpenHistoryPrefix(ctx, child)
	mustCheckpoint(t, err)
	_, inheritedItems, _, err := s.ReadSnapshot(ctx, child)
	mustCheckpoint(t, err)
	assertPrefixItems(t, fork, inheritedItems)
	mustCheckpoint(t, fork.Close())
	owned, _ := contextJob(t, s, child, "owned", "fixture", "fixture", struct{}{})
	// The ordinary child restore must seed positions but must not start
	// publishing the interactive checkpoint, even at the periodic boundary.
	reopened, err := New(s.directory)
	mustCheckpoint(t, err)
	view, err := reopened.OpenRestoreView(ctx, child)
	mustCheckpoint(t, err)
	items, ops, err := view.Take(ctx, child)
	mustCheckpoint(t, err)
	if len(ops) != 1 || ops[0].ID != owned.ID {
		t.Fatalf("Take returned inherited operations: %+v", ops)
	}
	index := reopened.writeStateCache[child].restoreIndex
	index.appends = restoreCheckpointInterval - 1
	mustCheckpoint(t, reopened.SaveRestoreCheckpoint(child))
	prefix, err := reopened.OpenHistoryPrefix(ctx, child)
	mustCheckpoint(t, err)
	defer prefix.Close()
	assertPrefixItems(t, prefix, items)
	assertPrefixOperation(t, prefix, owned)
	for _, op := range []operation.Operation{inherited, inheritedIntent} {
		if _, ok, err := prefix.Operation(ctx, op.ID); ok || err != nil {
			t.Fatalf("inherited Operation %s: present=%t err=%v", op.ID, ok, err)
		}
	}
	mustCheckpoint(t, reopened.AppendInput(ctx, child, inbox.Input{ID: "after", Kind: inbox.InputExternal, Payload: []byte(`"next"`)}))
	if _, err := os.Stat(reopened.checkpointPath(child)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ordinary child restore published a checkpoint: %v", err)
	}
}

func TestHistoryPrefixRecoversWriteHeadAfterFailedAppend(t *testing.T) {
	ctx := t.Context()
	s, id, _ := newRestoreFixture(t)
	op, _ := contextJob(t, s, id, "intent", "fixture", "fixture", struct{}{})
	path := s.sessionPath(id)
	canonical := readCheckpointFixtureFile(t, path)
	// A failed file write must evict the mutable head. Put back the same
	// committed log with an incomplete tail to simulate recovery on retry.
	mustCheckpoint(t, os.Rename(path, path+".saved"))
	mustCheckpoint(t, os.Mkdir(path, 0o700))
	newOp := op
	newOp.Status = operation.StatusCompleted
	newOp.State = []byte(`{"body":"complete"}`)
	if err := s.SaveOperation(ctx, id, newOp); err == nil {
		t.Fatal("fixture did not fail a canonical append")
	}
	if _, ok := s.cachedWriteState(id); ok {
		t.Fatal("failed append retained the write head and positions")
	}
	mustCheckpoint(t, os.Remove(path))
	mustCheckpoint(t, os.Rename(path+".saved", path))
	loose := append(bytes.Clone(canonical), `{"type":"operation","data":`...)
	mustCheckpoint(t, os.WriteFile(path, loose, 0o600))
	prefix, err := s.OpenHistoryPrefix(ctx, id)
	mustCheckpoint(t, err)
	defer prefix.Close()
	if prefix.Last() != 4 || prefix.size != int64(len(canonical)) {
		t.Fatalf("recovered prefix: sequence=%d bytes=%d", prefix.Last(), prefix.size)
	}
	assertPrefixOperation(t, prefix, op)
	mustCheckpoint(t, s.SaveOperation(ctx, id, newOp))
	latest, err := s.OpenHistoryPrefix(ctx, id)
	mustCheckpoint(t, err)
	defer latest.Close()
	assertPrefixOperation(t, prefix, op)
	assertPrefixOperation(t, latest, newOp)
	if got, _, err := s.readState(ctx, id); err != nil || !reflect.DeepEqual(got.Operations, []operation.Operation{newOp}) {
		t.Fatalf("canonical retry did not replace the loose tail: operations=%+v err=%v", got.Operations, err)
	}
}

func TestWriteHeadDropsTerminalStateWithoutChangingRestoreOrReview(t *testing.T) {
	ctx := t.Context()
	s, id, _ := newRestoreFixture(t)
	checkpointWriteHead(t, s, id)
	const handle = "ended-child"
	op, job := contextJob(t, s, id, handle, "SubagentStart", "subagent", childPlan{Action: "start", ParentID: string(id), Template: "fixture"})
	live, _ := contextJob(t, s, id, "live", "fixture", "fixture", struct{}{})
	job.TerminalResult = strings.Repeat("result", 32<<10)
	step, err := operation.UpdateRemoteJob(op, job, operation.StatusCompleted)
	mustCheckpoint(t, err)
	mustCheckpoint(t, s.SaveOperation(ctx, id, *step.Operation))
	assertHead := func(s *Store) {
		t.Helper()
		head, _, ok := s.getCachedWriteState(id)
		if !ok || len(head.Operations) != 2 {
			t.Fatal("missing write head or operation identity")
		}
		got := head.Operations[head.operationPositions[op.ID]]
		if got.State != nil || got.Status != step.Operation.Status || got.Type != op.Type || got.Version != op.Version {
			t.Fatalf("terminal write head retained state or lost validation metadata: stateBytes=%d status=%s type=%s version=%d", len(got.State), got.Status, got.Type, got.Version)
		}
		if !bytes.Equal(head.Operations[head.operationPositions[live.ID]].State, live.State) {
			t.Fatal("nonterminal write head lost its State")
		}
	}
	assertHead(s)
	reopened, err := New(s.directory)
	mustCheckpoint(t, err)
	view, err := reopened.OpenCheckpointedRestoreView(ctx, id)
	mustCheckpoint(t, err)
	if view.index.savedSize == 0 {
		t.Fatal("fixture did not restore from the older checkpoint")
	}
	_, ops, err := view.Take(ctx, id)
	mustCheckpoint(t, err)
	if len(ops) != 2 || !reflect.DeepEqual(ops[0], *step.Operation) || !reflect.DeepEqual(ops[1], live) {
		t.Fatal("Take no longer returns full-fidelity Operations")
	}
	assertHead(reopened)
	wrongVersion := *step.Operation
	wrongVersion.Version++
	if err := reopened.SaveOperation(ctx, id, wrongVersion); err == nil || !strings.Contains(err.Error(), "type and version cannot change") {
		t.Fatalf("wrong terminal version: %v", err)
	}
	// The preceding rejection evicted the head. Review needs the terminal
	// child's plan, which must now come from the correct canonical position.
	mustCheckpoint(t, reopened.AppendHostRecord(ctx, id, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostChildReview,
		ChildReview: &sessionstore.ChildReview{Handle: handle, InputID: "review", ChildID: "child", Decision: "accept", Reason: "verified result"}}))
	assertHead(reopened)
	state, err := reopened.ContextState(ctx, id)
	mustCheckpoint(t, err)
	if _, current := state.Children.Current[handle]; current || state.Children.Processed.Count != 1 ||
		!reflect.DeepEqual(state.Children.ByEnding, []contextstate.ChildCount{{Template: "fixture", EndedBy: contextstate.EndedByFinish, Count: 1}}) {
		t.Fatalf("terminal child review did not settle the completed child: %+v", state.Children)
	}
	if row := state.RenderWindow(0).Children.Current[handle]; row.Accept != contextstate.AcceptAccepted || row.ReviewReason != "verified result" || row.Report != "" {
		t.Fatalf("terminal row lost the review or invented a Finish: %+v", row)
	}
	canonical, _, err := reopened.readState(ctx, id)
	mustCheckpoint(t, err)
	if !reflect.DeepEqual(state, canonical.ContextProjection.State) {
		t.Fatal("terminal review changed context projection relative to replay")
	}
	checkpointWriteHead(t, reopened, id)
	view, err = reopened.OpenCheckpointedRestoreView(ctx, id)
	mustCheckpoint(t, err)
	defer view.Close()
	if view.index.savedSize != view.committedSize {
		t.Fatal("fixture did not restore the checkpoint containing the settled report row")
	}
	if got := view.state.ContextProjection.State.RenderWindow(0).Children.Current[handle]; !reflect.DeepEqual(got, state.RenderWindow(0).Children.Current[handle]) {
		t.Fatalf("terminal review row changed after restoring the checkpoint: %+v", got)
	}
}

func assertPrefixItems(t *testing.T, prefix *HistoryPrefix, want []sessionstore.Item) {
	t.Helper()
	for start := 0; start < len(want); {
		end := min(start+2, len(want))
		page, err := prefix.Items(t.Context(), sessionstore.Sequence(start), 2)
		mustCheckpoint(t, err)
		if !reflect.DeepEqual(page.Items, want[start:end]) || page.More != (end < len(want)) || page.NextAfter != sessionstore.Sequence(end) {
			t.Fatalf("page [%d:%d] = %+v", start, end, page)
		}
		start = end
	}
}

func assertPrefixOperation(t *testing.T, prefix *HistoryPrefix, want operation.Operation) {
	t.Helper()
	got, ok, err := prefix.Operation(t.Context(), want.ID)
	if err != nil || !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("operation %s: present=%t stateBytes=%d, want=%d err=%v", want.ID, ok, len(got.State), len(want.State), err)
	}
}
