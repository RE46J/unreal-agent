package host

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestMemorySnapshotSessionUpdatesAndReplacement(t *testing.T) {
	h := newTestHost(t, t.TempDir())
	s, err := h.Create(t.Context(), Options{ID: "diagnostic-private-id"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Submit(timeout(t), s.Generation, input("one", "diagnostic-private-body")); err != nil {
		t.Fatal(err)
	}
	check := func(s *Session, status SessionMemorySnapshot) {
		t.Helper()
		// The diagnostic must not use Session/Host record locks, even while
		// the observer reads the correlated state of the same Session.
		h.mu.Lock()
		s.mu.Lock()
		status.Items, status.Operations, status.Submissions = int64(len(s.items)), int64(len(s.operations)), int64(len(s.submissions))
		resultCh := make(chan MemorySnapshot, 1)
		go func() { resultCh <- h.MemorySnapshot() }()
		var snapshot MemorySnapshot
		select {
		case snapshot = <-resultCh:
		case <-time.After(time.Second):
			s.mu.Unlock()
			h.mu.Unlock()
			t.Fatal("MemorySnapshot waited for a canonical lock")
		}
		s.mu.Unlock()
		h.mu.Unlock()
		t.Logf("scalar snapshot longest lock hold: %d ns", snapshot.LongestLockNS)
		if snapshot.Sessions != status || snapshot.LongestLockNS <= 0 {
			t.Fatalf("snapshot %+v, want Sessions %+v", snapshot, status)
		}
		data, err := json.Marshal(snapshot)
		if err != nil || bytes.Contains(data, []byte("diagnostic-private")) {
			t.Fatalf("non-scalar snapshot: %s: %v", data, err)
		}
	}
	check(s, SessionMemorySnapshot{Running: 1})
	detach, err := h.ObserveSession(t.Context(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer detach()
	stop(t, s)
	check(s, SessionMemorySnapshot{Stopped: 1})
	resumed, err := h.Resume(t.Context(), Options{ID: s.ID})
	if err != nil {
		t.Fatal(err)
	}
	check(resumed, SessionMemorySnapshot{Running: 1})
}

func TestMemorySnapshotOperationReplacementAndFork(t *testing.T) {
	var h Host
	s := &Session{running: true, operations: make(map[operation.ID]operation.Operation)}
	h.trackSessionMemory(s, true)
	check := func(want SessionMemorySnapshot) {
		t.Helper()
		if got := h.MemorySnapshot().Sessions; got != want {
			t.Fatalf("snapshot %+v, want %+v", got, want)
		}
	}
	// Exercise overwrite and fork cleanup via the existing write hooks.
	s.mu.Lock()
	s.setOperation(operation.Operation{ID: "one", State: []byte(`{"a":true}`)})
	s.setOperation(operation.Operation{ID: "one", State: []byte(`{}`)})
	s.setOperation(operation.Operation{ID: "empty"})
	s.mu.Unlock()
	check(SessionMemorySnapshot{Running: 1, Operations: 2, States: 1, StateBytes: 2})
	s.mu.Lock()
	s.rememberOwnedItem(sessionstore.Item{Sequence: 1, Kind: sessionstore.ItemFork, Data: sessionstore.Fork{}}, false)
	s.mu.Unlock()
	check(SessionMemorySnapshot{Running: 1, Items: 1})
}

func TestMemorySnapshotReleasedChild(t *testing.T) {
	h := newTestHost(t, t.TempDir())
	s, err := h.Create(t.Context(), Options{ID: "short", Lifecycle: "child", TextOnlyChild: true, Initial: []inbox.Input{input("task", "fixture")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Wait(timeout(t)); err != nil {
		t.Fatal(err)
	}
	// Calling release twice also checks the existing identity guard; Wait
	// can complete immediately before the background release acquires h.mu.
	h.release(s)
	if got := h.MemorySnapshot().Sessions; got != (SessionMemorySnapshot{}) {
		t.Fatalf("released child still counted: %+v", got)
	}
}

func TestMemorySnapshotFailedSession(t *testing.T) {
	cause := errors.New("synthetic model failure")
	h, err := New(t.Context(), Config{Directory: t.TempDir(), Build: factory(modelFunc(func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
		return llm.Response{}, cause
	})), PermissionMaximum: permission.Unrestricted()})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s, err := h.Create(t.Context(), Options{ID: "failed", Policy: permission.Unrestricted(),
		PermissionMode: permission.FullAccess, Initial: []inbox.Input{input("task", "fixture")}})
	if err != nil {
		t.Fatal(err)
	}
	detach, err := h.ObserveSession(t.Context(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer detach()
	failure := s.Wait(timeout(t))
	if !errors.Is(failure, cause) {
		t.Fatal(failure)
	}
	if got := h.MemorySnapshot().Sessions; got.Running != 0 || got.Stopped != 0 || got.Failed != 1 || got.Items == 0 || got.Submissions != 1 {
		t.Fatalf("failed Session accounting: %+v", got)
	}
	before, err := s.Inspect(0, 128)
	if err != nil || before.Running || before.Failure != failure.Error() || !before.Permissions.Stopped ||
		before.Permissions.Mode != permission.ReadOnly || before.Permissions.SelectedMode != permission.FullAccess {
		t.Fatalf("original stopped status: running=%t failure=%q permissions=%+v err=%v", before.Running, before.Failure, before.Permissions, err)
	}
	detach()
	assertInteractiveReleased(t, h, s)
	after, err := s.Inspect(0, 128)
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Fatal("release changed failed View or permission state", err)
	}
	if _, err = s.PermissionControl(s.Generation); !errors.Is(err, ErrStopped) {
		t.Fatal("failed Session regained live permission control", err)
	}
	assertInteractiveReleased(t, h, s)
}
