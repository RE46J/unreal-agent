package viewer

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/internal/testsession"
)

func TestChildPageAcrossArchiveConversion(t *testing.T) {
	f := ownershipFixture(t)
	ctx, id := t.Context(), f.child.ID
	_, err := f.child.Stop(ctx, f.child.Generation, inbox.StopHard, "fixture")
	must(t, err)
	must(t, f.child.Wait(ctx))
	store, err := localfile.OpenExisting(f.dir)
	must(t, err)
	moved, err := store.ArchiveChild(ctx, localfile.ArchiveEntry{ChildID: id, ParentID: f.parent.ID, OperationID: "start-op", Status: operation.StatusCanceled})
	must(t, err)
	if !moved {
		t.Fatal("child still live")
	}
	r := ParentReader{Host: f.host, ParentID: f.parent.ID, Directory: f.dir, cache: newParentReadCache()}
	want, err := r.Inspect(ctx, id, 0, 128)
	must(t, err)
	for _, compress := range []bool{true, false} {
		// Force publication between checking lineage and reading the page.
		converted := false
		err = r.childRead(ctx, id, "", false, func(n *indexedChild, s *localfile.Store, _ *host.Session, _ []session.ID) error {
			if !converted {
				must(t, store.ConvertArchives(ctx, compress, 0, func(change localfile.ArchiveConversion) { converted = change.Changed }))
			}
			page, _, err := s.ChildViewPage(ctx, id, &n.cursor, 0, 128, true)
			if err == nil && (!converted || len(page.Items) == 0 || !reflect.DeepEqual(host.ProjectHistoryPage(page), want.History)) {
				t.Fatal("different page across archive conversion")
			}
			return err
		})
		must(t, err)
	}
}

func TestVisibleChildReadCacheAppendPageReplacementAndRelease(t *testing.T) {
	f := ownershipFixture(t)
	_, err := f.child.Stop(t.Context(), f.child.Generation, inbox.StopHard, "fixture")
	must(t, err)
	must(t, f.child.Wait(t.Context()))
	path := filepath.Join(f.dir, string(f.child.ID)+".session.jsonl")
	store, err := localfile.OpenExisting(f.dir)
	must(t, err)
	// Big historical bodies are deliberately not among the summary fields.
	must(t, store.AppendInput(t.Context(), f.child.ID, inbox.Input{ID: "old", Kind: inbox.InputExternal, Payload: []byte(`"` + strings.Repeat("old-only-content ", 16000) + `"`)}))
	must(t, store.AppendInput(t.Context(), f.child.ID, inbox.Input{ID: "latest", Kind: inbox.InputExternal, Payload: []byte(`"small latest input"`)}))
	before := fixtureLog(t, f, f.child.ID)
	cache := NewExtensionHandler(f.host, f.dir).cache
	r := ParentReader{Host: f.host, ParentID: f.parent.ID, Directory: f.dir, cache: cache}
	for _, key := range []string{"first", "second"} {
		if !cache.addScope(key, f.parent.ID) {
			t.Fatal("duplicate scope", key)
		}
		must(t, cache.updateScope(key, f.parent.ID, []session.ID{f.child.ID}))
	}
	display, err := r.visibleChild(t.Context(), f.child.ID, "first")
	must(t, err)
	cold := f.host.MemorySnapshot().ChildReadCache
	raw, err := json.Marshal(display)
	must(t, err)
	if cold.History.Entries != 1 || cold.History.Misses != 1 || cold.History.ReadBytes < uint64(len(before)) || cold.History.EstimatedBytes <= 0 || cold.History.EstimatedBytes >= int64(len(before))/2 || bytes.Contains(raw, []byte("old-only-content")) {
		t.Fatalf("initial observation cached old bodies or failed metrics: %+v, wire %d B", cold, len(raw))
	}
	display2, err := r.visibleChild(t.Context(), f.child.ID, "second")
	must(t, err)
	warm := f.host.MemorySnapshot().ChildReadCache
	if !reflect.DeepEqual(display, display2) || warm.History.Hits != 1 || warm.History.ReadBytes != cold.History.ReadBytes || warm.OperationReinterpreted != cold.OperationReinterpreted {
		t.Fatalf("warm observation reparsed immutable data: %+v => %+v", cold, warm)
	}
	page, err := r.childPage(t.Context(), f.child.ID, 0, 1, true, false)
	must(t, err)
	afterPage := f.host.MemorySnapshot().ChildReadCache
	pageBytes := bytes.SplitN(before, []byte{'\n'}, 3)[1]
	if len(page.History.Items) != 1 || page.History.NextAfter != 1 || !page.History.More || len(page.Operations) != 0 || afterPage.History.ReadBytes-warm.History.ReadBytes != uint64(len(pageBytes)+1) {
		t.Fatalf("page read did not use its one file range: %+v => %+v", warm, afterPage)
	}
	must(t, store.AppendInput(t.Context(), f.child.ID, inbox.Input{ID: "delta", Kind: inbox.InputExternal, Payload: []byte(`"canonical delta"`)}))
	appended := fixtureLog(t, f, f.child.ID)
	next, err := r.visibleChild(t.Context(), f.child.ID, "first")
	must(t, err)
	appendMetrics := f.host.MemorySnapshot().ChildReadCache
	if next.Row.Activity != "input: canonical delta" || next.Row.Cursor != display.Row.Cursor+1 || appendMetrics.History.ReadBytes-afterPage.History.ReadBytes != uint64(len(appended)-len(before)) {
		t.Fatalf("append was not exactly one new record: %+v => %+v", afterPage, appendMetrics)
	}
	// A writer that has not committed its last newline must not change the
	// row or make every unchanged poll reread the same torn tail.
	tail := []byte(`{"type":"item","data":`)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	must(t, err)
	_, err = file.Write(tail)
	must(t, err)
	must(t, file.Close())
	torn, err := r.visibleChild(t.Context(), f.child.ID, "first")
	must(t, err)
	tornMetrics := f.host.MemorySnapshot().ChildReadCache.History
	if !reflect.DeepEqual(torn, next) || tornMetrics.ReadBytes-appendMetrics.History.ReadBytes != uint64(len(tail)) {
		t.Fatal("torn tail was not ignored")
	}
	_, err = r.visibleChild(t.Context(), f.child.ID, "first")
	must(t, err)
	if got := f.host.MemorySnapshot().ChildReadCache.History; got.ReadBytes != tornMetrics.ReadBytes {
		t.Fatal("unchanged torn tail was reread", got)
	}
	for _, malformed := range [][]byte{[]byte("invalid committed record\n"), nil} {
		replacement := path + ".new"
		must(t, os.WriteFile(replacement, append(bytes.Clone(before), malformed...), 0o600))
		must(t, os.Rename(replacement, path))
		replaced, err := r.visibleChild(t.Context(), f.child.ID, "second")
		if malformed != nil {
			s := f.host.MemorySnapshot().ChildReadCache.History
			if err == nil || s.Entries != 0 || s.EstimatedBytes != 0 {
				t.Fatalf("failed replacement retained stale projected data: err=%v %+v", err, s)
			}
			continue
		}
		must(t, err)
		if !reflect.DeepEqual(display, replaced) {
			t.Fatal("new inode did not reset history, usage and activity")
		}
	}
	cache.removeScope("first")
	if f.host.MemorySnapshot().ChildReadCache.History.Entries != 1 {
		t.Fatal("releasing one display evicted another display's cache")
	}
	must(t, cache.updateScope("second", f.parent.ID, nil))
	cache.removeScope("second")
	final := f.host.MemorySnapshot().ChildReadCache.History
	if final.Entries != 0 || final.EstimatedBytes != 0 || len(cache.scopes) != 0 || len(cache.parents) != 0 {
		t.Fatalf("closed displays leaked a scoped child or parent: %+v", final)
	}
	t.Logf("source=%d B; cold=%d B; retained estimate=%d B; warm=0 B and 0 plan reinterprets; page=%d B; append=%d B; released=%+v",
		len(before), cold.History.ReadBytes, cold.History.EstimatedBytes, afterPage.History.ReadBytes-warm.History.ReadBytes, len(appended)-len(before), final)
}

func TestVisibleChildRowsMatchHistoryReplayAtFixedClock(t *testing.T) {
	f := ownershipFixture(t)
	_, err := f.child.Stop(t.Context(), f.child.Generation, inbox.StopHard, "fixture")
	must(t, err)
	must(t, f.child.Wait(t.Context()))
	store, err := localfile.OpenExisting(f.dir)
	must(t, err)
	cache := NewExtensionHandler(f.host, f.dir).cache
	cache.addScope("screen", f.parent.ID)
	defer cache.removeScope("screen")
	must(t, cache.updateScope("screen", f.parent.ID, []session.ID{f.child.ID}))
	r := ParentReader{Host: f.host, ParentID: f.parent.ID, Directory: f.dir, cache: cache}
	parent, err := r.Inspect(t.Context(), f.parent.ID, 0, 128)
	must(t, err)
	old, compact := New(SubagentOptions()), New(SubagentOptions())
	must(t, old.Replace(f.parent.ID, parent))
	must(t, compact.Replace(f.parent.ID, parent))
	for _, stimulus := range []string{"initial", "operation", "response", "finish"} {
		switch stimulus {
		case "operation":
			spec, err := json.Marshal(startSpec(t, f.child.ID, f.dir))
			must(t, err)
			payload, err := json.Marshal(inbox.ControlMessage{Mode: inbox.DispatchOperation, Parameters: inbox.OperationIntent{OperationID: "grand-start", ToolName: "SubagentStart", Spec: spec}})
			must(t, err)
			must(t, store.AppendInput(t.Context(), f.child.ID, inbox.Input{ID: "grand-start", Kind: inbox.InputControl, Payload: payload}))
		case "response":
			must(t, store.AppendTurn(t.Context(), f.child.ID, session.Turn{ID: "fixture-turn", Type: session.TurnRegular}))
			must(t, store.AppendModelResponse(t.Context(), f.child.ID, sessionstore.ModelResponse{TurnID: "fixture-turn", Response: llm.Response{Model: "synthetic-model", Usage: llm.Usage{InputTokens: 30, CachedInputTokens: 10, OutputTokens: 7}, Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "synthetic assistant activity"}}}}}))
		case "finish":
			must(t, store.AppendHostRecord(t.Context(), f.child.ID, sessionstore.HostRecord{Version: 1, Kind: "finish", Finish: &sessionstore.FinishRecord{Version: 1, ModelTurnID: "fixture-turn", Result: sessionstore.FinishResult{Status: "failed", Summary: "synthetic failed operation"}}}))
		}
		legacy, err := subagent.ReadChild(t.Context(), f.dir, f.child.ID, 0, 256)
		must(t, err)
		must(t, old.Replace(f.child.ID, legacy.View))
		d, err := r.visibleChild(t.Context(), f.child.ID, "screen")
		must(t, err)
		compact.setChildDisplay(f.child.ID, &d)
		at := parent.Session.Session.CreatedAt.Add(2 * time.Minute)
		for _, now := range []time.Time{at, at.Add(11 * time.Minute)} {
			a, b := old.Rows(now), compact.Rows(now)
			if !reflect.DeepEqual(a, b) {
				t.Fatalf("stimulus=%s clock=%s classic=%+v compact=%+v", stimulus, now, a, b)
			}
			t.Logf("stimulus=%s clock=creation+%s ordered=%v child_cursor=%d activity=%q recent_times=%d", stimulus, now.Sub(parent.Session.Session.CreatedAt), func() []session.ID {
				var ids []session.ID
				for _, row := range b {
					ids = append(ids, row.ID)
				}
				return ids
			}(), d.Row.Cursor, d.Row.Activity, len(b[1].RecentActivity))
		}
	}
}

func TestVisibleGrandchildReadsOnlyLineageOfUndisplayedAncestor(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	f := testsession.WriteWorkerTierTree(t, dir)
	store, err := localfile.OpenExisting(dir)
	must(t, err)
	_, rootItems, _, err := store.ReadSnapshot(ctx, "main")
	must(t, err)
	h, err := host.New(ctx, host.Config{Directory: dir, Build: func(context.Context, session.ID) (host.Runtime, error) {
		return host.Runtime{Builder: contextbuilder.NewBuilder(), LLM: &viewerLLM{}, Tools: tool.NewRegistry(tool.StaticTranslators{}), Operations: newHeldManager()}, nil
	}})
	must(t, err)
	defer h.Close()
	// Keep these logs live until we explicitly move the ancestor to archive.
	leadLease, err := store.AcquireWriter(f.Lead)
	must(t, err)
	defer leadLease.Close()
	id := f.Workers["qwen-archived"]
	lease, err := store.AcquireWriter(id)
	must(t, err)
	defer lease.Close()
	owner, err := h.Resume(ctx, host.Options{ID: "main", Configuration: rootItems[0].Data.(sessionstore.HostRecord).Configuration})
	must(t, err)
	leadPath := filepath.Join(dir, string(f.Lead)+".session.jsonl")
	leadBefore, err := os.ReadFile(leadPath)
	must(t, err)
	// The ancestor has much more history than the selected descendant.
	appendLead := func(id, text string) {
		t.Helper()
		must(t, store.AppendInput(ctx, f.Lead, inbox.Input{ID: inbox.ID(id), Kind: inbox.InputExternal, Payload: []byte(`"` + text + `"`)}))
	}
	appendLead("ancestor-large-input", strings.Repeat("ancestor history ", 32000))
	leadCold, err := os.ReadFile(leadPath)
	must(t, err)
	cache := NewExtensionHandler(h, dir).cache
	r := ParentReader{Host: h, ParentID: owner.ID, Directory: dir, cache: cache}
	for _, scope := range []string{"a", "b"} {
		cache.addScope(scope, owner.ID)
		must(t, cache.updateScope(scope, owner.ID, []session.ID{id}))
	}
	a, err := r.visibleChild(ctx, id, "a")
	must(t, err)
	cold := h.MemorySnapshot().ChildReadCache
	proof := cache.proofs[f.Lead]
	if len(cache.visible) != 1 || cache.visible[id] == nil || len(cache.proofs) != 1 || proof == nil || proof.refs != 1 || proof.bytes >= int64(len(leadCold))/10 || cold.History.Entries != 1 {
		t.Fatalf("nonvisible ancestor retained more than its lineage: %+v proof=%+v", cold, proof)
	}
	b, err := r.visibleChild(ctx, id, "b")
	must(t, err)
	warm := h.MemorySnapshot().ChildReadCache
	if !reflect.DeepEqual(a, b) || warm.History.ReadBytes != cold.History.ReadBytes || warm.OperationReinterpreted != cold.OperationReinterpreted {
		t.Fatalf("warm grandchild request reread ancestor: %+v -> %+v", cold, warm)
	}
	appendLead("ancestor-small-input", "new ancestor input")
	leadWithDelta, err := os.ReadFile(leadPath)
	must(t, err)
	_, err = r.visibleChild(ctx, id, "a")
	must(t, err)
	delta := h.MemorySnapshot().ChildReadCache
	if delta.History.ReadBytes-warm.History.ReadBytes != uint64(len(leadWithDelta)-len(leadCold)) || delta.OperationReinterpreted != warm.OperationReinterpreted {
		t.Fatalf("ancestor rescan did not read only the suffix: %+v -> %+v", warm, delta)
	}
	// Same-inode archive moves must not force either cache to replay.
	must(t, leadLease.Close())
	moved, err := store.ArchiveChild(ctx, localfile.ArchiveEntry{ChildID: f.Lead, ParentID: owner.ID, OperationID: "lead-start", Status: operation.StatusCompleted})
	must(t, err)
	if !moved {
		t.Fatal("ancestor did not move to archive")
	}
	_, err = r.visibleChild(ctx, id, "a")
	must(t, err)
	afterMove := h.MemorySnapshot().ChildReadCache
	if afterMove.History.ReadBytes != delta.History.ReadBytes || afterMove.OperationReinterpreted != delta.OperationReinterpreted {
		t.Fatalf("archive move reread ancestor: %+v -> %+v", delta, afterMove)
	}
	// The indexed page must also resolve the selected child's new archive path.
	pageBefore, err := r.childPage(ctx, id, 0, 2, true, false)
	must(t, err)
	must(t, lease.Close())
	moved, err = store.ArchiveChild(ctx, localfile.ArchiveEntry{ChildID: id, ParentID: f.Lead, OperationID: "qwen-archived", Status: operation.StatusCompleted})
	must(t, err)
	if !moved {
		t.Fatal("selected child did not move to archive")
	}
	_, err = r.visibleChild(ctx, id, "a")
	must(t, err)
	pageAfter, err := r.childPage(ctx, id, 0, 2, true, false)
	must(t, err)
	if !reflect.DeepEqual(pageBefore, pageAfter) || len(pageAfter.History.Items) != 2 || !pageAfter.History.More {
		t.Fatal("selected archive page differs from the original indexed page")
	}
	cache.removeScope("a")
	if cache.proofs[f.Lead] != proof || cache.visible[id] == nil {
		t.Fatal("first scope's exit evicted the other scope's proof")
	}
	cache.removeScope("b")
	released := h.MemorySnapshot().ChildReadCache.History
	if released.Entries != 0 || released.EstimatedBytes != 0 || len(cache.proofs) != 0 || len(cache.parents) != 0 {
		t.Fatalf("grandchild scope retained its ancestor after exit: %+v", released)
	}
	t.Logf("ancestor log %d -> %d B; proof estimate %d B; cold total %d B; warm/archive=0 B and 0 reinterprets; ancestor delta=%d B; released=%+v", len(leadBefore), len(leadCold), proof.bytes, cold.History.ReadBytes, delta.History.ReadBytes-warm.History.ReadBytes, released)
}
