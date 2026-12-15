package subagent_test

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	sub "github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func continueRequest(parent *host.Session, handle operation.ID, n int, text string) sub.ControlRequest {
	return sub.ControlRequest{ParentID: parent.ID, ParentGeneration: parent.Generation, OperationID: handle, ChildID: sub.ChildID(parent.ID, handle), InputID: inbox.ID(fmt.Sprintf("again-%d", n)), Text: text}
}

func continued(t *testing.T, parent *host.Session, r sub.ControlRequest, n int) (sub.Handle, inbox.PeerMessage) {
	t.Helper()
	receipt, err := sub.ContinueChild(t.Context(), parent, r)
	if err != nil {
		t.Fatal(err)
	}
	if again, e := sub.ContinueChild(t.Context(), parent, r); e != nil || again != receipt {
		t.Fatalf("retry: %+v %v", again, e)
	}
	id := sub.StartOperationID(parent.ID, r.InputID)
	for end := time.Now().Add(15 * time.Second); ; {
		op, _ := parent.Operation(id)
		if op.Status == operation.StatusFailed || op.Status == operation.StatusCanceled {
			state, _ := operation.DecodeRemoteJobState(op)
			t.Fatalf("rework %d: %s %s", n, op.Status, state.TerminalError)
		}
		if op.Status == operation.StatusCompleted && parent.HasChildReport(id) {
			h := childHandle(t, op)
			if h.OperationID != r.OperationID || h.ChildID != r.ChildID || h.Finish == nil || h.Finish.Rework != uint64(n) || h.Finish.Result.Summary != fmt.Sprintf("continued %d", n) {
				t.Fatalf("wrong attempt: %+v / %+v", h, h.Finish)
			}
			v, e := parent.Inspect(0, 512)
			if e != nil {
				t.Fatal(e)
			}
			for _, item := range v.History.Items {
				if in, ok := item.Data.(inbox.Input); ok {
					if p, e := in.DecodePeerMessage(); e == nil && p.Kind == "ended" && p.Attempt == string(id) && p.Handle == string(r.OperationID) && p.ReportLocator == h.FinishLocator && strings.Contains(p.Text, fmt.Sprintf("(rework %d)", n)) {
						return h, p
					}
				}
			}
			t.Fatal("missing ended notice")
		}
		if time.Now().After(end) {
			v, _ := parent.Inspect(0, 1)
			t.Fatalf("rework %d: timeout %s %s", n, op.Status, v.Failure)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestContinueEndedChild(t *testing.T) {
	for _, task := range []string{"complete", "no-finish", "wait"} {
		t.Run(task, func(t *testing.T) {
			work, dir := t.TempDir(), t.TempDir()
			_, parent, _ := checkParent(t, work, dir, permission.FullAccess, task, sub.BriefFields{Title: "one scope"})
			if task == "wait" {
				op := waitReady(t, parent)
				if _, e := sub.ContinueChild(t.Context(), parent, continueRequest(parent, op.ID, 0, "bad")); e == nil || !strings.Contains(e.Error(), "send") {
					t.Fatalf("live continue: %v", e)
				}
				if _, e := parent.CancelChildOperation(t.Context(), parent.Generation, "cancel", op.ID); e != nil {
					t.Fatal(e)
				}
			}
			start := awaitChild(t, parent, true)
			if string(start.Status) != map[string]string{"complete": "completed", "wait": "canceled", "no-finish": "failed"}[task] {
				t.Fatal(start.Status)
			}
			endedNotice(t, parent, start.ID)
			store, e := localfile.New(dir)
			if e != nil {
				t.Fatal(e)
			}
			child := sub.ChildID(parent.ID, start.ID)
			waitArchive := func(n uint64) {
				t.Helper()
				for end := time.Now().Add(5 * time.Second); ; {
					a, e := store.ArchiveIndex(child)
					if e == nil && !a.Pending && a.Rework == n && (n == 0 || a.Status == operation.StatusCompleted) {
						path, err := store.ResolveSessionPath(child)
						if err != nil {
							t.Fatal(err)
						}
						if _, plainErr := os.Stat(path); os.IsNotExist(plainErr) {
							if _, gzipErr := os.Stat(path + ".gz"); gzipErr == nil {
								return
							}
						}
					}
					if time.Now().After(end) {
						t.Fatalf("archive %d: %+v %v", n, a, e)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			waitArchive(0)
			before, e := sub.ReadChildSnapshot(t.Context(), dir, child)
			if e != nil {
				t.Fatal(e)
			}
			tree := analysis.NewTreeReader(dir)
			if _, e := tree.Read(t.Context(), parent.ID, time.Now(), nil, nil); e != nil {
				t.Fatal(e)
			}
			usage, e := sub.OpenUsageReader(dir)
			if e != nil {
				t.Fatal(e)
			}
			initial, e := usage.Read(t.Context(), parent.ID, time.Now(), time.Hour)
			if e != nil || len(initial.TopChildren) != 1 {
				t.Fatal(initial, e)
			}
			for n := 1; n <= 2; n++ {
				req := continueRequest(parent, start.ID, n, "same scope")
				req.Review = "reject"
				req.InputID += "-review"
				if _, e := sub.ReviewChild(t.Context(), parent, req); e != nil {
					t.Fatal(e)
				}
				h, _ := continued(t, parent, continueRequest(parent, start.ID, n, "same scope"), n)
				waitArchive(uint64(n))
				after, e := sub.ReadChildSnapshot(t.Context(), dir, child)
				if e != nil || !reflect.DeepEqual(before.Configuration, after.Configuration) || after.FinishLocator != h.FinishLocator {
					t.Fatal(e, after.Configuration, after.Finish)
				}
				state, e := parent.ContextState(t.Context())
				if e != nil {
					t.Fatal(e)
				}
				row := state.Children.Current[string(start.ID)]
				if row.Accept != contextstate.AcceptPending || row.Title != "one scope" || row.Report != h.FinishLocator || row.Rework != uint64(n) || row.State != contextstate.ChildFinished {
					t.Fatalf("state: %+v settled=%+v", row, state.Children.Settled)
				}
				report, e := usage.Read(t.Context(), parent.ID, time.Now(), time.Hour)
				if e != nil || len(report.TopChildren) != 1 || report.TopChildren[0].State != "completed" || int(report.TopChildren[0].Own.Calls) != int(initial.TopChildren[0].Own.Calls)+n {
					t.Fatalf("usage: %+v %v initial=%+v", report.TopChildren, e, initial.TopChildren)
				}
				data, e := tree.Read(t.Context(), parent.ID, time.Now(), nil, nil)
				if e != nil || len(data.Report.Tree.Sessions) != 2 {
					t.Fatal(e, data.Report.Tree)
				}
				metric := data.Report.Tree.Sessions[1]
				if metric.Finish != "completed" || metric.Review != "" || metric.RejectionEvents != n || metric.Continuations != n {
					t.Fatalf("metric: %+v", metric)
				}
			}
			snap, e := sub.ReadChildSnapshot(t.Context(), dir, child)
			if e != nil {
				t.Fatal(e)
			}
			model := viewer.New(viewer.SubagentOptions())
			if e := model.Replace(child, snap.View); e != nil {
				t.Fatal(e)
			}
			original, _ := parent.Operation(start.ID)
			if !reflect.DeepEqual(original, start) {
				t.Fatal("rewrote original receipt")
			}
		})
	}
}

func TestContinueMachineCheckUsesNewBaseline(t *testing.T) {
	work := t.TempDir()
	gitRepo(t, work)
	_, parent, _ := checkParent(t, work, t.TempDir(), permission.FullAccess, "commit:first.txt", sub.BriefFields{Title: "same scope", MachineCheck: sub.MachineCheck{Command: "printf ok", Paths: "*.txt"}})
	op := awaitChild(t, parent, true)
	endedNotice(t, parent, op.ID)
	original := childHandle(t, op)
	h, peer := continued(t, parent, continueRequest(parent, op.ID, 1, "new file"), 1)
	if !peer.AutoAccepted || h.Check == nil || !h.Check.Passed || h.CheckStart.Head == original.CheckStart.Head || !reflect.DeepEqual(h.Check.Changed, []string{"next.txt"}) || len(childReviews(t, parent, op.ID)) != 2 {
		t.Fatalf("machine check: %+v %+v", peer, h.Check)
	}
}

func TestContinueInSingleSlotAndCancel(t *testing.T) {
	dir := t.TempDir()
	_, parent, templates := queueParent(t, t.TempDir(), dir, 1, func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
		return llm.Response{}, nil
	})
	handle := startLedgerChild(t, parent, templates, "task", "default", "complete", 0)
	awaitTerminalChild(t, parent, handle)
	endedNotice(t, parent, handle)
	r := continueRequest(parent, handle, 1, "hold")
	store, err := localfile.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	awaitBoundary(t, func() bool {
		entry, err := store.ArchiveIndex(r.ChildID)
		return err == nil && !entry.Pending
	})
	tree := analysis.NewTreeReader(dir)
	readMetric := func() analysis.SessionMetric {
		t.Helper()
		data, err := tree.Read(t.Context(), parent.ID, time.Now(), nil, nil)
		if err != nil || len(data.Report.Tree.Sessions) != 2 {
			t.Fatal(err, data.Report.Tree)
		}
		return data.Report.Tree.Sessions[1]
	}
	first := readMetric()
	if first.Finish != "completed" || first.EndedAt.IsZero() {
		t.Fatal(first)
	}
	// Both clients can see the same ended handle, but only one can own
	// its next turn. A lost acknowledgement is retried with the same ID.
	type outcome struct {
		req sub.ControlRequest
		err error
	}
	results := make(chan outcome, 2)
	for _, id := range []inbox.ID{"again-a", "again-b"} {
		req := r
		req.InputID = id
		go func() { _, err := sub.ContinueChild(t.Context(), parent, req); results <- outcome{req, err} }()
	}
	a, b := <-results, <-results
	if a.err != nil {
		a, b = b, a
	}
	if a.err != nil || b.err == nil {
		t.Fatalf("competing requests: %v, %v", a.err, b.err)
	}
	r = a.req
	id := sub.StartOperationID(parent.ID, r.InputID)
	for end := time.Now().Add(10 * time.Second); ; {
		op, _ := parent.Operation(id)
		h, e := sub.DecodeHandle(op)
		if e == nil && h.Started {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("never admitted: %s %+v %v", op.Status, h, e)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, e := sub.ContinueChild(t.Context(), parent, continueRequest(parent, handle, 2, "bad")); e == nil {
		t.Fatal("running child reopened")
	}
	if e := sub.ResumeChild(t.Context(), parent, r); e != nil {
		t.Fatal(e)
	}
	awaitBoundary(t, func() bool {
		view, err := sub.ReadChildSnapshot(t.Context(), dir, r.ChildID)
		return err == nil && view.Finish == nil
	})
	if live := readMetric(); live.Finish != "" || !live.EndedAt.IsZero() || live.Continuations != 1 {
		t.Fatalf("active continuation reused a prior end: %+v", live)
	}
	r.InputID = "stop-latest"
	if _, e := sub.CancelChild(t.Context(), parent, r); e != nil {
		t.Fatal(e)
	}
	if op := awaitTerminalChild(t, parent, id); op.Status != operation.StatusCanceled {
		t.Fatal(op.Status)
	}
	var entry localfile.ArchiveEntry
	awaitBoundary(t, func() bool {
		entry, err = store.ArchiveIndex(r.ChildID)
		return err == nil && entry.Rework == 1 && !entry.Pending
	})
	if canceled := readMetric(); canceled.Finish != "canceled" || !canceled.EndedAt.Equal(entry.EndedAt) || !canceled.EndedAt.After(first.EndedAt) {
		t.Fatalf("canceled continuation: %+v, archive: %+v", canceled, entry)
	}
	continued(t, parent, continueRequest(parent, handle, 2, "same scope"), 2)
}

func TestContinueFromModel(t *testing.T) {
	var handle atomic.Value
	var sent atomic.Bool
	model := func(ctx context.Context, r llm.Request, _ llm.RequestOptions) (llm.Response, error) {
		// Only answer the new external turn, not the preceding asynchronous ended notice.
		asked := false
		for _, item := range r.Input {
			if msg, ok := item.Data.(llm.Message); ok && msg.Role == llm.RoleUser && strings.Contains(msg.Text, "explicit re-review request") {
				asked = true
			}
		}
		if h := handle.Load(); asked && h != nil && sent.CompareAndSwap(false, true) {
			return response("SubagentStart", fmt.Sprintf(`{"action":"continue","template":"*","handle":%q,"task":"fix this"}`, h)), nil
		}
		return llm.Response{}, nil
	}
	_, parent, templates := queueParent(t, t.TempDir(), t.TempDir(), 1, model)
	start := startLedgerChild(t, parent, templates, "task", "default", "complete", 0)
	awaitTerminalChild(t, parent, start)
	endedNotice(t, parent, start)
	handle.Store(start)
	if _, err := parent.Submit(t.Context(), parent.Generation, inbox.Input{ID: "next", Kind: inbox.InputExternal, Payload: []byte(`"explicit re-review request"`)}); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(12 * time.Second); ; {
		id, n := parent.ChildAttempt(start)
		op, _ := parent.Operation(id)
		if n == 1 && parent.HasChildReport(id) {
			h := childHandle(t, op)
			if h.Finish == nil || h.Finish.Rework != 1 || h.OperationID != start {
				t.Fatal(h)
			}
			if _, count := endedNotice(t, parent, start); count != 1 {
				t.Fatal("duplicate notice alongside direct result", count)
			}
			state, e := parent.ContextState(t.Context())
			if e != nil || state.Children.Current[string(start)].Report != h.FinishLocator {
				t.Fatal(e, state.Children)
			}
			return
		}
		if time.Now().After(end) {
			v, _ := parent.Inspect(0, 1)
			t.Fatalf("no model continuation: %s %d %s %v", id, n, op.Status, v.Failure)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestContinueAfterParentRestarts(t *testing.T) {
	dir := t.TempDir()
	idle := func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
		return llm.Response{}, nil
	}
	h, parent, templates := ledgerParent(t, dir, host.Create, 1, idle)
	handle := startLedgerChild(t, parent, templates, "task", "default", "complete", 0)
	awaitTerminalChild(t, parent, handle)
	endedNotice(t, parent, handle)
	continued(t, parent, continueRequest(parent, handle, 1, "first"), 1)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	_, parent, _ = ledgerParent(t, dir, host.Resume, 1, idle)
	if id, n := parent.ChildAttempt(handle); id != sub.StartOperationID(parent.ID, "again-1") || n != 1 {
		t.Fatal(id, n)
	}
	continued(t, parent, continueRequest(parent, handle, 2, "second"), 2)
	if _, n := endedNotice(t, parent, handle); n != 3 {
		t.Fatal(n)
	}
}
