package tui

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"github.com/unreallabsai/unreal-agent/internal/testsession"
)

func TestVisibleChildFramesMatchLegacyReplayAtFixedClocks(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(t.TempDir(), "sessions")
	f := testsession.WriteWorkerTierTree(t, dir)
	store, err := localfile.OpenExisting(dir)
	check(err)
	// Keep the fixture archives under our explicit control during the test.
	for _, id := range append([]session.ID{f.Lead}, fixtureWorkerIDs(f.Workers)...) {
		lease, err := store.AcquireWriter(id)
		check(err)
		defer lease.Close()
	}
	_, items, _, err := store.ReadSnapshot(ctx, "main")
	check(err)
	h, err := host.New(ctx, host.Config{Directory: dir, Build: func(ctx context.Context, _ session.ID) (host.Runtime, error) {
		return host.Runtime{Builder: contextbuilder.NewBuilder(), LLM: archiveAnalysisModel{}, Tools: tool.NewRegistry(tool.StaticTranslators{}), Operations: operation.NewLocalOperationManager(ctx)}, nil
	}})
	check(err)
	defer h.Close()
	main, err := h.Resume(ctx, host.Options{ID: "main", Configuration: items[0].Data.(sessionstore.HostRecord).Configuration})
	check(err)
	socketDir, err := os.MkdirTemp("/tmp", "ua-stage1-frame-")
	check(err)
	defer os.RemoveAll(socketDir)
	socket := filepath.Join(socketDir, "host.sock")
	serve, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- gateway.ListenAndServe(serve, socket, gateway.Config{Host: h, Extension: viewer.NewExtensionHandler(h, dir)})
	}()
	defer func() { stop(); check(<-done) }()
	local := gateway.NewClient(socket)
	defer local.Close()
	for {
		if _, err := local.Version(ctx, main.ID); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("gateway never became ready")
		case <-time.After(time.Millisecond):
		}
	}
	remote := viewer.Remote{ParentID: main.ID, Parent: local, Call: local.Extension, CallPages: local.ExtensionPages}
	client := viewer.NewClient(remote, viewer.New(viewer.SubagentOptions()), nil)
	check(client.Refresh(ctx, main.ID))
	panel := viewer.NewPanel(ctx, main.ID, client)
	defer panel.Close()
	parent, err := main.Inspect(0, 256)
	check(err)
	base := viewer.New(viewer.SubagentOptions())
	check(base.Replace(main.ID, parent))
	readLegacy := func(id session.ID) {
		t.Helper()
		// Old live projection was assembled from the original history pages.
		snapshot, items, ops, err := store.ReadSnapshot(ctx, id)
		check(err)
		check(base.Replace(id, host.View{Session: snapshot, Operations: ops,
			History: host.ProjectHistoryPage(sessionstore.Page{Items: items, NextAfter: sessionstore.Sequence(len(items))})}))
	}
	selectChild := func(id session.ID) {
		t.Helper()
		readLegacy(id)
		check(base.Select(id))
		msg, ok := panel.Command(ctx, "/child "+string(id))
		if !ok || !strings.HasPrefix(msg, "Selected ") {
			t.Fatal(msg, ok)
		}
	}
	selectChild(f.Lead)
	s := Snapshot{ID: main.ID, Connected: true, Running: true}
	compare := func(label string, history *host.HistoryPage) {
		t.Helper()
		for _, now := range []time.Time{f.At.Add(3 * time.Minute), f.At.Add(13 * time.Minute)} {
			for _, mode := range []ViewMode{ViewChat, ViewSplit, ViewOrchestration} {
				old := viewer.PanelSnapshot{ParentID: main.ID, Selected: base.Selected(), Rows: base.Rows(now), Transcript: history}
				current := panel.Snapshot(now)
				if current.Problem != "" {
					t.Fatal(current.Problem)
				}
				frame := func(p viewer.PanelSnapshot) Frame {
					return RenderFrame(s, UIState{Now: now, Viewer: p, Theme: Theme{Plain: true}, View: mode}, 150, 36)
				}
				a, b := frame(old), frame(current)
				if !reflect.DeepEqual(a, b) {
					t.Fatalf("%s %s +%s: frames diverged\nold:\n%s\nnew:\n%s", label, mode, now.Sub(f.At), strings.Join(a.Lines, "\n"), strings.Join(b.Lines, "\n"))
				}
				t.Logf("%s mode=%s clock=+%s lines=%d sha256=%x", label, mode, now.Sub(f.At), len(b.Lines), sha256.Sum256([]byte(strings.Join(b.Lines, "\n"))))
			}
		}
	}
	compare("lead selection", nil)

	worker := f.Workers["flash-failed"]
	// Preserve the classic projection of both observations when focus moves.
	// Passive Split merely displays the end metadata of the unselected lead.
	selectChild(worker)
	compare("grandchild selection", nil)
	snapshot, items, _, err := store.ReadSnapshot(ctx, worker)
	check(err)
	if snapshot.Session.ID != worker || len(items) < 3 {
		t.Fatal("expected enough grandchild history for forward pages")
	}
	page := host.ProjectHistoryPage(sessionstore.Page{Items: items[:2], NextAfter: 2, More: true})
	if msg, _ := panel.Command(ctx, "/child-history 0 2"); msg != "History next=2 more=true" {
		t.Fatal(msg)
	}
	compare("page 1", &page)
	page = host.ProjectHistoryPage(sessionstore.Page{Items: items[2:], NextAfter: sessionstore.Sequence(len(items))})
	if msg, _ := panel.Command(ctx, "/child-next"); msg != fmt.Sprintf("History next=%d more=false", len(items)) {
		t.Fatal(msg)
	}
	compare("page 2", &page)
	check(store.AppendInput(ctx, worker, inbox.Input{ID: "stage1-display-delta", Kind: inbox.InputExternal, Payload: []byte(`"synthetic follow-up"`)}))
	readLegacy(worker)
	// /child on the already selected child clears the transcript and observes
	// the newly committed suffix without changing the canonical selection.
	panel.Command(ctx, "/child "+string(worker))
	compare("appended activity", nil)
}

func fixtureWorkerIDs(workers map[string]session.ID) []session.ID {
	ids := make([]session.ID, 0, len(workers))
	for _, id := range workers {
		ids = append(ids, id)
	}
	return ids
}
