package host

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
)

func TestInteractiveReleaseAfterStopAndLastObservation(t *testing.T) {
	dir := t.TempDir()
	var builds, requests atomic.Int32
	build := factory(modelFunc(func(ctx context.Context, r llm.Request, o llm.RequestOptions) (llm.Response, error) {
		requests.Add(1)
		return echo(ctx, r, o)
	}))
	h, err := New(t.Context(), Config{Directory: dir, Build: func(ctx context.Context, id session.ID) (Runtime, error) {
		builds.Add(1)
		return build(ctx, id)
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	ctx := timeout(t)
	s, err := h.Create(ctx, Options{ID: "interactive", Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatal(err)
	}
	detach1, err := h.ObserveSession(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer detach1()
	detach2, err := h.ObserveSession(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer detach2()
	sub, err := s.Subscribe(0, 16, 128)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	in := input("message", "synthetic canonical text")
	receipt, err := s.Submit(ctx, s.Generation, in)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := operation.NewValueSpec([]byte(`{"result":"example"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SubmitOperation(ctx, s.Generation, "fixture-operation", "value", "Value", spec); err != nil {
		t.Fatal(err)
	}
	stop(t, s)
	var final Event
	for event := range sub.Events {
		final = event
	}
	if final.Kind != "stopped" || final.Generation != s.Generation {
		t.Fatalf("terminal event changed: %+v", final)
	}
	before, err := s.Inspect(0, 4096)
	if err != nil || before.Running || before.Revision != final.Revision {
		t.Fatal(before, err)
	}
	tail, err := s.InspectBefore(0, 2)
	if err != nil || !tail.History.Older || tail.HistoryState == nil {
		t.Fatal(tail, err)
	}
	op, ok := s.Operation("value")
	if !ok || op.Status != operation.StatusCompleted {
		t.Fatal(op)
	}
	if got := h.MemorySnapshot().Sessions; got.Stopped != 1 || got.Items == 0 || got.Operations != 0 || got.StateBytes != 0 {
		t.Fatalf("stopped observed projection was released: %+v", got)
	}
	detach1()
	sub.Cancel()
	if got := h.MemorySnapshot().Sessions; got.Stopped != 1 || got.Items == 0 {
		t.Fatalf("release ignored remaining observer: %+v", got)
	}
	detach2()
	detach2()
	assertInteractiveReleased(t, h, s)

	path := filepath.Join(dir, string(s.ID)+".session.jsonl")
	encodedBefore, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	modelCalls := requests.Load()
	attached, err := h.Attach(s.ID)
	if err != nil || attached != s {
		t.Fatal("lost stopped generation", attached, err)
	}
	v, err := attached.Inspect(0, 4096)
	if err != nil || !reflect.DeepEqual(v, before) {
		t.Fatal("stopped read changed the view", err)
	}
	v, err = attached.InspectBefore(0, 2)
	if err != nil || !reflect.DeepEqual(v, tail) {
		t.Fatal("backward history metadata changed", err)
	}
	if got, ok := attached.Operation("value"); !ok || !reflect.DeepEqual(got, op) {
		t.Fatal("detached operation changed", got)
	}
	if got, err := attached.Submit(ctx, s.Generation, in); err != nil || got != receipt {
		t.Fatal("detached duplicate receipt changed", got, err)
	}
	if _, err := attached.Submit(ctx, s.Generation, input("new", "must not run")); !errors.Is(err, ErrStopped) {
		t.Fatal("stopped Session admitted a prompt", err)
	}
	encodedAfter, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(encodedAfter, encodedBefore) || builds.Load() != 1 || requests.Load() != modelCalls {
		t.Fatal("historical reads started execution or rewrote the log", err)
	}
	assertInteractiveReleased(t, h, s)

	reconnect, err := h.ObserveSession(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer reconnect()
	if got := h.MemorySnapshot().Sessions; got.Stopped != 1 || got.Items != int64(len(before.History.Items)) || builds.Load() != 1 {
		t.Fatalf("stopped attachment failed to restore only the view: %+v", got)
	}
	resumed, err := h.Resume(ctx, Options{ID: s.ID})
	if err != nil || resumed.Generation == s.Generation {
		t.Fatal("explicit resume did not advance generation", err)
	}
	if _, err = resumed.Submit(ctx, s.Generation, in); !errors.Is(err, ErrStaleGeneration) {
		t.Fatal("old generation accepted after resume", err)
	}
	if got, err := resumed.Submit(ctx, resumed.Generation, in); err != nil || got != receipt {
		t.Fatal("resume lost original receipt", got, err)
	}
	stop(t, resumed)
	if got := h.MemorySnapshot().Sessions; got.Stopped != 1 || got.Items <= int64(len(before.History.Items)) || builds.Load() != 2 {
		t.Fatalf("observation did not survive generation change: %+v", got)
	}
	reconnect()
	assertInteractiveReleased(t, h, resumed)
}

func TestInteractiveDetachAloneLeavesModelAndIdleOwner(t *testing.T) {
	entered, unblock := make(chan struct{}), make(chan struct{})
	h, err := New(t.Context(), Config{Directory: t.TempDir(), Build: factory(modelFunc(func(ctx context.Context, r llm.Request, o llm.RequestOptions) (llm.Response, error) {
		close(entered)
		select {
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		case <-unblock:
			return echo(ctx, r, o)
		}
	}))})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	ctx := timeout(t)
	s, err := h.Create(ctx, Options{ID: "detach-first"})
	if err != nil {
		t.Fatal(err)
	}
	detach, err := h.ObserveSession(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer detach()
	if _, err = s.Submit(ctx, s.Generation, input("work", "model running")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("no model request")
	}
	detach()
	if running, _ := s.ModelBusy(); !running || h.MemorySnapshot().Sessions.Running != 1 {
		t.Fatal("detach removed in-flight model owner")
	}
	close(unblock)
	waitSelection(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.running && s.coordinatorIdle
	})
	if got, err := h.Attach(s.ID); err != nil || got != s || h.MemorySnapshot().Sessions.Running != 1 {
		t.Fatal("detach removed Session waiting for input", err)
	}
	if _, err := h.Resume(ctx, Options{ID: s.ID}); !errors.Is(err, localfile.ErrWriterOwned) {
		t.Fatal("idle Session lost writer ownership", err)
	}
	stop(t, s)
	assertInteractiveReleased(t, h, s)
}

func TestInteractiveLateSubscriptionCancelResumeAndFork(t *testing.T) {
	ctx := timeout(t)
	dir := t.TempDir()
	h := newTestHost(t, dir)
	s, err := h.Create(ctx, Options{ID: "old"})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := s.Subscribe(0, 128, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	if _, err := s.Submit(ctx, s.Generation, input("one", "prefix")); err != nil {
		t.Fatal(err)
	}
	stop(t, s)
	old, err := s.Inspect(0, 128)
	if err != nil {
		t.Fatal(err)
	}
	var turn session.TurnID
	for _, item := range old.History.Items {
		if value, ok := item.Data.(session.Turn); ok {
			turn = value.ID
		}
	}
	if turn == "" {
		t.Fatal("missing forkable turn")
	}
	raw, err := localfile.OpenExisting(dir)
	if err != nil {
		t.Fatal(err)
	}
	var resumed *Session
	var resumeErr, forkErr error
	var wg sync.WaitGroup
	start := make(chan struct{})
	wg.Go(func() { <-start; resumed, resumeErr = h.Resume(ctx, Options{ID: s.ID}) })
	wg.Go(func() { <-start; sub.Cancel() })
	wg.Go(func() { <-start; _, forkErr = raw.Fork(ctx, "branch", s.ID, turn) })
	close(start)
	wg.Wait()
	if resumeErr != nil || forkErr != nil || resumed.Generation == s.Generation {
		t.Fatal("resume/detach/fork race", resumeErr, forkErr)
	}
	if s.items != nil || h.MemorySnapshot().Sessions.Running != 1 {
		t.Fatal("late detach retained old history or evicted the new owner")
	}
	if got, err := s.Inspect(0, 128); err != nil || !reflect.DeepEqual(got, old) {
		t.Fatal("old stopped view picked up the resumed generation's appends", err)
	}
	branch, err := h.Resume(ctx, Options{ID: "branch"})
	if err != nil {
		t.Fatal(err)
	}
	v, err := branch.Inspect(0, 128)
	if err != nil || v.Session.Session.ID != "branch" {
		t.Fatal(v, err)
	}
	var found bool
	for _, item := range v.History.Items {
		if f, ok := item.Data.(sessionstore.Fork); ok && f.ParentID == s.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("fork no longer inherited released Session history")
	}
	if _, err = h.Attach("unknown"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("attach created unknown Session", err)
	}
}

func TestInteractiveReleasedChildReviewReceiptAndConflict(t *testing.T) {
	ctx := timeout(t)
	h := newTestHost(t, t.TempDir())
	s, err := h.Create(ctx, Options{ID: "review-owner"})
	if err != nil {
		t.Fatal(err)
	}
	const handle = "start-op"
	spec, err := operation.NewRemoteJobSpec(operation.RemoteJobPlan{
		Type: "subagent", Version: 1, Data: []byte(`{"Action":"start","ParentID":"review-owner"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SubmitOperation(ctx, s.Generation, "start-request", handle, "SubagentStart", spec); err != nil {
		t.Fatal(err)
	}
	review := sessionstore.ChildReview{InputID: "review", Handle: handle, ChildID: string(identity.ChildID(s.ID, handle)), Decision: "accept"}
	receipt, err := s.RecordChildReview(ctx, s.Generation, review)
	if err != nil || receipt.Sequence == 0 {
		t.Fatal(receipt, err)
	}
	stop(t, s)
	assertInteractiveReleased(t, h, s)
	if got, err := s.RecordChildReview(ctx, s.Generation, review); err != nil || got != receipt {
		t.Fatal("stopped review lost its original receipt", got, err)
	}
	review.Decision = "reject"
	if _, err := s.RecordChildReview(ctx, s.Generation, review); !errors.Is(err, ErrConflict) {
		t.Fatal("stopped duplicate review did not detect different payload", err)
	}
	review.InputID = "new-review"
	if _, err := s.RecordChildReview(ctx, s.Generation, review); !errors.Is(err, ErrStopped) {
		t.Fatal("stopped Session admitted a new review", err)
	}
	assertInteractiveReleased(t, h, s)
}

func assertInteractiveReleased(t *testing.T, h *Host, s *Session) {
	t.Helper()
	h.mu.Lock()
	resident, stopped := h.sessions[s.ID], h.stopped[s.ID]
	h.mu.Unlock()
	s.mu.Lock()
	cleared := s.items == nil && s.operations == nil && s.terminalOperations == nil && s.stoppedHistory == nil && !s.historyLoaded &&
		s.submissions == nil && s.descendantUsage == nil && s.runtime.Builder == nil
	s.mu.Unlock()
	if got := h.MemorySnapshot().Sessions; resident != nil || stopped != s || !cleared || got != (SessionMemorySnapshot{}) {
		t.Fatalf("stopped generation retained history: resident=%t stopped=%t cleared=%t memory=%+v", resident != nil, stopped == s, cleared, got)
	}
}
