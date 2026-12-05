package viewer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
)

func TestVisibleChildPanelSelectionSplitAndSocketRelease(t *testing.T) {
	f := ownershipFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("/tmp", "ua-child-view-")
	must(t, err)
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "host.sock")
	handler := NewExtensionHandler(f.host, f.dir)
	serveCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- gateway.ListenAndServe(serveCtx, socket, gateway.Config{Host: f.host, Extension: handler})
	}()
	defer func() { stop(); must(t, <-done) }()
	local := gateway.NewClient(socket)
	defer local.Close()
	for {
		if _, err = local.Version(ctx, f.parent.ID); err == nil {
			break
		}
		if !pause(ctx, time.Millisecond) {
			t.Fatal("gateway never became ready")
		}
	}
	remote := Remote{ParentID: f.parent.ID, Parent: local, Call: local.Extension, CallPages: local.ExtensionPages}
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
