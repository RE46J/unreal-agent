package viewer

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

type operationPageReader struct {
	cursorReader
	reads  []operation.ID
	latest map[operation.ID]operation.Operation
}

func (r *operationPageReader) Operation(_ context.Context, _ session.ID, oid operation.ID) (operation.Operation, error) {
	r.reads = append(r.reads, oid)
	if op, ok := r.latest[oid]; ok {
		return op, nil
	}
	return operation.Operation{}, fs.ErrNotExist
}

func TestOperationPagesMergeAndResolveOnlyDisappearedUnfinished(t *testing.T) {
	const id session.ID = "parent"
	old := opFromSpec("old-child", startSpec(t, id, t.TempDir()))
	old.Status = operation.StatusCompleted
	live := opFromSpec("live-child", startSpec(t, id, t.TempDir()))
	first := view(id, "g", 1, input(1, "first"))
	first.Operations = []operation.Operation{old, live}
	r := &operationPageReader{cursorReader: cursorReader{current: first}, latest: make(map[operation.ID]operation.Operation)}
	c := NewClient(r, New(SubagentOptions()), nil)
	must(t, c.Refresh(t.Context(), id))
	for range 3 {
		r.current.Operations = []operation.Operation{live}
		must(t, c.Refresh(t.Context(), id))
	}
	if len(r.reads) != 0 {
		t.Fatal("unchanged page fetched operations", r.reads)
	}
	finished := live
	finished.Status = operation.StatusFailed
	r.latest[live.ID] = finished
	r.current.Revision = 2
	r.current.Operations = nil
	must(t, c.Refresh(t.Context(), id))
	if !reflect.DeepEqual(r.reads, []operation.ID{live.ID}) {
		t.Fatal("read IDs other than the formerly unfinished operation", r.reads)
	}
	// An ID read may see past a queued older checkpoint. A later revision
	// number on that queued event doesn't make the already terminal op live.
	must(t, c.Model.Apply(id, host.Event{Kind: "operation", Generation: "g", Revision: 3, Operation: &live}))
	oldChild, _, err := DecodeSubagent(id, old)
	must(t, err)
	liveChild, _, err := DecodeSubagent(id, live)
	must(t, err)
	if row(t, c.Model, oldChild.ID).ParentOperationStatus != old.Status || row(t, c.Model, liveChild.ID).ParentOperationStatus != finished.Status || c.Model.sessions[id].operationRawCapacity != 0 {
		t.Fatal("lost terminal lineage or retained raw state", c.Model.Rows(epoch))
	}
	r.current.Revision = 4
	must(t, c.Refresh(t.Context(), id))
	if len(r.reads) != 1 {
		t.Fatal("repeated terminal lookup", r.reads)
	}
	// A fresh epoch rebuilds canonical state, rather than retaining old edges.
	r.current = view(id, "next", 1, input(1, "new generation"))
	r.current.Operations = []operation.Operation{live}
	must(t, c.Refresh(t.Context(), id))
	if _, ok := c.Model.Detail(oldChild.ID, epoch); ok || row(t, c.Model, liveChild.ID).ParentOperationStatus != live.Status {
		t.Fatal("generation change did not replace the viewer projection")
	}
	r.current.Revision = 2
	r.current.Operations = nil
	delete(r.latest, live.ID)
	must(t, c.Refresh(t.Context(), id))
	if _, ok := c.Model.Detail(liveChild.ID, epoch); ok || len(r.reads) != 2 {
		t.Fatal("missing operation left a live child or retried", r.reads)
	}
}

func TestRemoteChildOperationUsesVerifiedLineageAndScope(t *testing.T) {
	f := ownershipFixture(t)
	ctx := t.Context()
	_, err := f.child.Stop(ctx, f.child.Generation, inbox.StopHard, "fixture")
	must(t, err)
	must(t, f.child.Wait(ctx))
	store, err := localfile.OpenExisting(f.dir)
	must(t, err)
	spec := startSpec(t, f.child.ID, f.dir)
	raw, err := json.Marshal(spec)
	must(t, err)
	payload, err := json.Marshal(inbox.ControlMessage{Mode: inbox.DispatchOperation, Parameters: inbox.OperationIntent{OperationID: "own-op", ToolName: "SubagentStart", Spec: raw}})
	must(t, err)
	must(t, store.AppendInput(ctx, f.child.ID, inbox.Input{ID: "dispatch-own", Kind: inbox.InputControl, Payload: payload}))
	op := opFromSpec("own-op", spec)
	op.Status = operation.StatusCompleted
	must(t, store.SaveOperation(ctx, f.child.ID, op))
	h := NewExtensionHandler(f.host, f.dir)
	r := Remote{ParentID: f.parent.ID, Parent: ParentReader{Host: f.host, ParentID: f.parent.ID}, Call: func(ctx context.Context, raw jsontext.Value) (jsontext.Value, error) {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/v1/extension", bytes.NewReader(raw))
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		return jsontext.Value(out.Body.Bytes()), nil
	}}
	page, err := r.Inspect(ctx, f.child.ID, 0, 1)
	must(t, err)
	if len(page.Operations) != 0 {
		t.Fatal("unrelated terminal operation crossed child page", page.Operations)
	}
	value, err := r.Operation(ctx, f.child.ID, op.ID)
	must(t, err)
	if value.ID != op.ID || value.Status != op.Status || !bytes.Equal(value.State, op.State) {
		t.Fatalf("wrong terminal checkpoint: %+v", value)
	}
	if _, err := r.Operation(ctx, f.child.ID, "start-op"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("child operation crossed into parent", err)
	}
	value, err = r.Operation(ctx, f.parent.ID, "start-op")
	must(t, err)
	if value.ID != "start-op" {
		t.Fatal("parent lookup did not route to its reader", value.ID)
	}
	const stranger session.ID = "unrelated-child"
	_, err = store.Create(ctx, stranger)
	must(t, err)
	if _, err := r.Operation(ctx, stranger, op.ID); !errors.Is(err, ErrUnavailable) {
		t.Fatal("unrelated child passed lineage verification", err)
	}
	q := extensionRequest{Action: "child_operation", ParentID: f.parent.ID, ID: f.child.ID, OperationID: op.ID, Scope: "screen"}
	if !h.cache.addScope(q.Scope, q.ParentID) {
		t.Fatal("scope not created")
	}
	defer h.cache.removeScope(q.Scope)
	if _, err := r.exchange(ctx, q); !errors.Is(err, ErrUnavailable) {
		t.Fatal("unselected child passed scope verification", err)
	}
	must(t, h.cache.updateScope(q.Scope, q.ParentID, []session.ID{q.ID}))
	reply, err := r.exchange(ctx, q)
	must(t, err)
	if reply.Operation == nil || reply.Operation.ID != op.ID {
		t.Fatal("scoped checkpoint missing", reply.Operation)
	}
}

func TestViewerResubscribeMergesPageOperations(t *testing.T) {
	first := view("s", "g", 1, input(1, "one"))
	first.History.More = true
	first.Operations = []operation.Operation{{ID: "first", Type: operation.TypeShell, Status: operation.StatusCompleted, State: []byte(`"first payload"`)}}
	second := view("s", "g", 2, input(2, "two"))
	second.Operations = []operation.Operation{{ID: "second", Type: operation.TypeShell, Status: operation.StatusFailed, State: []byte(`"second payload"`)}}
	r := &fakeReader{subscriptions: []host.Subscription{
		{Initial: first, Events: events(host.Event{Kind: "gap", Generation: "g", Revision: 3})},
		{Initial: first, Events: events(host.Event{Kind: "stopped", Generation: "g", Revision: 3})},
	}, pages: map[sessionstore.Sequence]host.View{1: second}}
	c := NewClient(r, nil, nil)
	must(t, c.Watch(t.Context(), "s", nil))
	s := row(t, c.Model, "s")
	if s.Cursor != 2 || s.NeedsResync || len(s.Operations) != 2 || s.Operations[0].ID != "first" || s.Operations[1].ID != "second" {
		t.Fatal("resubscribe lost operations from a different page", s)
	}
}
