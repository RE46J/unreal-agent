package viewer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

func openChildGateway(t *testing.T, f viewerOwnershipFixture) (context.Context, Remote) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	dir, err := os.MkdirTemp("/tmp", "ua-child-view-")
	must(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "host.sock")
	handler := NewExtensionHandler(f.host, f.dir)
	serveCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- gateway.ListenAndServe(serveCtx, socket, gateway.Config{Host: f.host, Extension: handler})
	}()
	t.Cleanup(func() { stop(); must(t, <-done) })
	local := gateway.NewClient(socket)
	t.Cleanup(func() { local.Close() })
	for {
		if _, err = local.Version(ctx, f.parent.ID); err == nil {
			break
		}
		if !pause(ctx, time.Millisecond) {
			t.Fatal("gateway never became ready")
		}
	}
	remote := Remote{ParentID: f.parent.ID, Parent: local, Call: local.Extension, CallPages: local.ExtensionPages}
	return ctx, remote
}

func TestVisibleChildPanelSelectionSplitAndSocketRelease(t *testing.T) {
	f := ownershipFixture(t)
	ctx, remote := openChildGateway(t, f)
	c := NewClient(remote, New(SubagentOptions()), nil)
	must(t, c.Refresh(ctx, f.parent.ID))
	panel := NewPanel(ctx, f.parent.ID, c)
	defer panel.Close()
	assertEntries := func(want int64) {
		t.Helper()
		for f.host.MemorySnapshot().ChildReadCache.History.Entries != want {
			if !pause(ctx, 2*time.Millisecond) {
				t.Fatalf("visible entries didn't reach %d: %+v", want, f.host.MemorySnapshot().ChildReadCache.History)
			}
		}
	}
	assertEntries(0)
	panel.SetTopologyVisible(true)
	assertEntries(1)
	panel.refreshChildren() // Wait for the in-flight display to reach the Model.
	if got := row(t, c.Model, f.child.ID); got.Cursor == 0 || got.Runtime != RuntimeUnknown {
		t.Fatalf("Split did not observe child, or inferred liveness: %+v", got)
	}
	panel.SetTopologyVisible(false)
	assertEntries(0)
	if _, ok := panel.Command(ctx, "/child "+string(f.child.ID)); !ok {
		t.Fatal("selection command not handled")
	}
	assertEntries(1)
	if msg, ok := panel.Command(ctx, "/child-history 0 1"); !ok || msg != "History next=1 more=true" {
		t.Fatal(msg, ok)
	}
	if got := panel.Snapshot(time.Now()); got.Transcript == nil || len(got.Transcript.Items) != 1 {
		t.Fatal("selected child lost its explicit history page")
	}
	if msg, _ := panel.Command(ctx, "/child-next"); msg != "History next=2 more=false" {
		t.Fatal(msg)
	}
	panel.Command(ctx, "/child "+string(f.parent.ID))
	assertEntries(0)
	if got := panel.Snapshot(time.Now()); got.Transcript != nil || panel.MemorySnapshot().TranscriptItemSlots != 0 {
		t.Fatal("leaving selection retained the explicit history page")
	}
	// Closing a Panel cancels its open HTTP scope even without a scope.set.
	panel.SetTopologyVisible(true)
	assertEntries(1)
	panel.Close()
	assertEntries(0)
	if _, err := remote.readVisibleChild(ctx, "nonexistent", f.child.ID); !errors.Is(err, ErrUnavailable) {
		t.Fatal("a closed or unknown scope could retain a view", err)
	}
}

func TestChildProgressScopeGatewayNotifiesWithoutInput(t *testing.T) {
	f := ownershipFixture(t)
	ctx, r := openChildGateway(t, f)
	client := NewClient(r, New(SubagentOptions()), nil)
	must(t, client.Refresh(ctx, f.parent.ID))
	panel := NewPanel(ctx, f.parent.ID, client)
	defer panel.Close()
	panel.SetTopologyVisible(true)
	wait := func(ok func(Row) bool) {
		t.Helper()
		for {
			if ok(row(t, client.Model, f.child.ID)) {
				return
			}
			select {
			case <-panel.Updates():
			case <-ctx.Done():
				t.Fatal("state not received", ctx.Err())
			}
		}
	}
	wait(func(r Row) bool { return r.Cursor > 0 })
	before := f.builds.Load()
	start := time.Now()
	f.parent.SetChildModelProgress(f.child.ID, host.ModelProgress{Phase: host.ModelStreaming})
	wait(func(r Row) bool { return r.ModelPhase == host.ModelStreaming })
	t.Log("streaming", time.Since(start))
	retry := time.Now().UTC().Add(time.Minute)
	start = time.Now()
	f.parent.SetChildModelProgress(f.child.ID, host.ModelProgress{UsageRetryAt: retry})
	wait(func(r Row) bool { return r.ModelPhase == "" && r.UsageWaitUntil.Equal(retry) })
	t.Log("usage wait", time.Since(start))
	start = time.Now()
	f.parent.SetChildModelProgress(f.child.ID, host.ModelProgress{Phase: host.ModelRequesting})
	wait(func(r Row) bool { return r.ModelPhase == host.ModelRequesting && r.UsageWaitUntil.IsZero() })
	t.Log("resume", time.Since(start))
	f.parent.SetChildModelProgress(f.child.ID, host.ModelProgress{})
	wait(func(r Row) bool { return r.ModelPhase == "" && r.UsageWaitUntil.IsZero() })
	if f.builds.Load() != before {
		t.Fatal("observation started a runtime")
	}
}

func TestChildProgressScopeGatewayFiltersSignals(t *testing.T) {
	f := ownershipFixture(t)
	ctx, remote := openChildGateway(t, f)
	scope, closeScope := context.WithCancel(ctx)
	ready := make(chan struct{})
	changed := make(chan []session.ID, 3)
	done := make(chan error, 1)
	go func() {
		done <- remote.watchChildScope(scope, "updates", func() { close(ready) }, func(ids []session.ID) { changed <- ids })
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	defer func() { closeScope(); <-done }()
	must(t, remote.setVisibleChildren(ctx, "updates", []session.ID{f.child.ID}))
	f.parent.SetChildModelProgress("untracked", host.ModelProgress{Phase: host.ModelStreaming})
	f.parent.SetChildModelProgress(f.child.ID, host.ModelProgress{Phase: host.ModelRequesting})
	select {
	case ids := <-changed:
		if len(ids) != 1 || ids[0] != f.child.ID {
			t.Fatal("unscoped change", ids)
		}
	case <-ctx.Done():
		t.Fatal("no notification from gateway")
	}
	// The parent stopping invalidates live progress even when a transport
	// never forwarded an explicit empty snapshot for the child.
	_, err := f.parent.Stop(ctx, f.parent.Generation, inbox.StopHard, "fixture stop")
	must(t, err)
	must(t, f.parent.Wait(ctx))
	select {
	case ids := <-changed:
		if !slices.Equal(ids, []session.ID{f.child.ID}) {
			t.Fatal("wrong stop hint", ids)
		}
	case <-ctx.Done():
		t.Fatal("missing parent shutdown signal")
	}
}
