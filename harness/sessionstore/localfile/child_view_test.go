package localfile

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func TestChildViewPageReadsReferencedAndUnfinishedCheckpoints(t *testing.T) {
	ctx := t.Context()
	s, err := New(t.TempDir())
	mustCheckpoint(t, err)
	const id session.ID = "child-view"
	_, err = s.Create(ctx, id)
	mustCheckpoint(t, err)
	mustCheckpoint(t, s.AppendTurn(ctx, id, session.Turn{ID: "turn", Type: session.TurnRegular}))
	mustCheckpoint(t, s.AppendModelResponse(ctx, id, sessionstore.ModelResponse{TurnID: "turn", Response: llm.Response{}}))
	selected := operation.Operation{ID: "selected", Type: operation.TypeShell, Version: 1, Status: operation.StatusReady}
	other := selected
	other.ID = "unrelated"
	live := selected
	live.ID = "live"
	appendStatus := func(call string, ops ...operation.Operation) {
		t.Helper()
		v := sessionstore.ToolCallStatus{TurnID: "turn", CallID: call, Operations: ops}
		for _, op := range ops {
			v.Status.WaitingFor = append(v.Status.WaitingFor, op.ID)
		}
		mustCheckpoint(t, s.AppendToolCallStatus(ctx, id, v))
	}
	appendStatus("first", selected, live)
	appendStatus("second", other)
	selected.Status, selected.State = operation.StatusFailed, []byte(`{"TerminalError":"selected"}`)
	other.Status, other.State = operation.StatusCompleted, []byte(`"`+strings.Repeat("unrelated output ", 8192)+`"`)
	mustCheckpoint(t, s.SaveOperation(ctx, id, selected))
	mustCheckpoint(t, s.SaveOperation(ctx, id, other))
	var c ChildViewCursor
	read := func() {
		t.Helper()
		mustCheckpoint(t, s.ReadChildView(ctx, id, &c, func(session.Session) {}, func(sessionstore.Item) {}, func(operation.Operation) {}))
	}
	read()
	revision := c.Revision()
	page, ops, err := s.ChildViewPage(ctx, id, &c, 2, 1, true)
	mustCheckpoint(t, err)
	if len(page.Items) != 1 || page.NextAfter != 3 || !page.More || len(ops) != 2 || ops[0].ID != live.ID || ops[1].ID != selected.ID || ops[1].Status != selected.Status || !bytes.Equal(ops[1].State, selected.State) {
		t.Fatalf("wrong page checkpoint selection: page=%+v ops=%+v", page, ops)
	}
	if want := c.items[2].size + c.operations[selected.ID].size; c.LastReadBytes() != want {
		t.Fatalf("selected page read %d bytes, want %d", c.LastReadBytes(), want)
	}
	selectedBytes := c.LastReadBytes()
	page, ops, err = s.ChildViewPage(ctx, id, &c, 4, 1, true)
	mustCheckpoint(t, err)
	if len(page.Items) != 0 || len(ops) != 1 || ops[0].ID != live.ID || c.LastReadBytes() != c.operations[live.ID].size {
		t.Fatalf("empty page sought unrelated terminal states: %d B, %+v", c.LastReadBytes(), ops)
	}
	live.Status = operation.StatusCompleted
	mustCheckpoint(t, s.SaveOperation(ctx, id, live))
	read()
	page, ops, err = s.ChildViewPage(ctx, id, &c, 4, 1, true)
	mustCheckpoint(t, err)
	if page.NextAfter != 4 || len(ops) != 0 || c.Revision() <= revision || c.LastReadBytes() != 0 {
		t.Fatalf("operation-only revision/empty page: revision=%d, %d B, %d ops", c.Revision(), c.LastReadBytes(), len(ops))
	}
	found, err := s.ChildViewOperation(ctx, id, &c, other.ID)
	mustCheckpoint(t, err)
	if !bytes.Equal(found.State, other.State) || c.LastReadBytes() != c.operations[other.ID].size {
		t.Fatalf("single checkpoint read %d B", c.LastReadBytes())
	}
	t.Logf("referenced + live page: %d B; all-terminal empty page: 0 B; explicit unrelated checkpoint: %d B", selectedBytes, c.LastReadBytes())
	if _, err = s.ChildViewOperation(ctx, id, &c, "unknown"); !errors.Is(err, fs.ErrNotExist) || c.LastReadBytes() != 0 {
		t.Fatalf("missing operation = %v, read %d B", err, c.LastReadBytes())
	}
	if _, err = s.ChildViewOperation(ctx, "another-child", &c, other.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("cursor exposed another session: %v", err)
	}
}

func TestChildViewOperationRejectsReplacedPrefix(t *testing.T) {
	ctx := t.Context()
	s, err := New(t.TempDir())
	mustCheckpoint(t, err)
	const id session.ID = "replace-child-view"
	_, err = s.Create(ctx, id)
	mustCheckpoint(t, err)
	mustCheckpoint(t, s.AppendTurn(ctx, id, session.Turn{ID: "turn", Type: session.TurnRegular}))
	op := operation.Operation{ID: "op", Type: operation.TypeShell, Version: 1, Status: operation.StatusReady}
	mustCheckpoint(t, s.AppendToolCallStatus(ctx, id, sessionstore.ToolCallStatus{TurnID: "turn", CallID: "call", Status: tool.CallStatus{WaitingFor: []operation.ID{op.ID}}, Operations: []operation.Operation{op}}))
	var c ChildViewCursor
	mustCheckpoint(t, s.ReadChildView(ctx, id, &c, func(session.Session) {}, func(sessionstore.Item) {}, func(operation.Operation) {}))
	path := s.sessionPath(id)
	data, err := os.ReadFile(path)
	mustCheckpoint(t, err)
	mustCheckpoint(t, os.WriteFile(path+".replacement", data, 0o600))
	mustCheckpoint(t, os.Rename(path+".replacement", path))
	if _, err := s.ChildViewOperation(ctx, id, &c, op.ID); err == nil || c.LastReadBytes() != 0 {
		t.Fatalf("stale cursor read replacement checkpoint, err=%v bytes=%d", err, c.LastReadBytes())
	}
}
