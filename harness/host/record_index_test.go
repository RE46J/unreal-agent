package host

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func indexOperation(t *testing.T, id operation.ID, p archivePlan) operation.Operation {
	t.Helper()
	data, err := json.Marshal(p)
	checkHostRestore(t, err)
	spec, err := operation.NewRemoteJobSpec(operation.RemoteJobPlan{Type: "subagent", Version: 1, Data: data})
	checkHostRestore(t, err)
	return operation.Operation{ID: id, Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength, Status: operation.StatusCompleted}
}

func archiveRecordChild(t *testing.T, store *localfile.Store, parent session.ID, handle operation.ID) session.ID {
	t.Helper()
	id := identity.ChildID(parent, handle)
	ok, err := store.ArchiveChild(t.Context(), localfile.ArchiveEntry{ParentID: parent, ChildID: id, OperationID: handle, Status: operation.StatusCompleted})
	if err != nil || !ok {
		t.Fatal("archive", id, err)
	}
	return id
}

// Keep the clock (including checkpoint offsets) deterministic. Each golden
// digest is from 97e8e8c's full scan of the same logs. Hash complete ordered
// matches and each distinct locator's full and paged response, not just counts.
func TestRecordIndexMatchesFullScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := permission.WithPolicy(t.Context(), permission.Unrestricted())
		store, child := childArchiveFixture(t, operation.StatusCompleted, true, false, false)
		s := &Session{ID: "parent", ctx: ctx, store: store}
		const text = "改行\n\"quoted\""
		checkHostRestore(t, store.AppendInput(ctx, s.ID, input("root", text)))
		checkHostRestore(t, store.AppendTurn(ctx, s.ID, session.Turn{ID: "first", Type: session.TurnRegular}))
		checkHostRestore(t, store.AppendModelResponse(ctx, s.ID, sessionstore.ModelResponse{TurnID: "first", Response: llm.Response{Output: []llm.Item{
			{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: text}},
			{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "pair", Name: "two", Arguments: text}},
		}}}))
		checkHostRestore(t, store.AppendToolCallStatus(ctx, s.ID, sessionstore.ToolCallStatus{TurnID: "first", CallID: "failed", Status: tool.CallStatus{Error: "preview", ErrorTruncated: true, OriginalError: []byte(text)}}))
		checkHostRestore(t, store.AppendHostRecord(ctx, s.ID, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostChildReview, ChildReview: &sessionstore.ChildReview{InputID: "review", Handle: "start", ChildID: string(child), Decision: "accept"}}))
		time.Sleep(time.Second)
		boundary := time.Now()
		grand := identity.ChildID(child, "grand")
		_, err := store.Create(ctx, grand)
		checkHostRestore(t, err)
		checkHostRestore(t, store.AppendInput(ctx, grand, input("grand", text)))
		checkHostRestore(t, store.AppendTurn(ctx, child, session.Turn{ID: "one", Type: session.TurnRegular}))
		start := indexOperation(t, "grand", archivePlan{Version: 1, Action: "start", ParentID: child, ChildID: grand})
		peer := indexOperation(t, "send", archivePlan{Version: 1, Action: "send", ParentID: child, Handle: "another"})
		checkHostRestore(t, store.AppendToolCallStatus(ctx, child, sessionstore.ToolCallStatus{TurnID: "one", CallID: "pair", Operations: []operation.Operation{start, peer}, Status: tool.CallStatus{WaitingFor: []operation.ID{"grand", "send"}}}))
		checkHostRestore(t, store.SaveOperation(ctx, child, start))
		finish := func(n uint64) {
			checkHostRestore(t, store.AppendHostRecord(ctx, child, sessionstore.HostRecord{Version: 1, Kind: "finish", Finish: &sessionstore.FinishRecord{Version: 1, ModelTurnID: "one", Rework: n, Result: sessionstore.FinishResult{Status: "completed", Summary: fmt.Sprintf("report %d\nsecond", n), Next: text}}}))
		}
		finish(0)
		archiveRecordChild(t, store, child, "grand")
		archiveRecordChild(t, store, s.ID, "start")
		_, err = store.Fork(ctx, "fork", s.ID, "first")
		checkHostRestore(t, err)
		fork := &Session{ID: "fork", ctx: ctx, store: store}
		checkHostRestore(t, store.AppendInput(ctx, fork.ID, input("fork", text)))
		verify := func(name string, owner *Session, want string) {
			t.Helper()
			h := sha256.New()
			seen := make(map[record.Locator]bool)
			queries := []record.Query{
				{}, {Kind: record.SessionItem}, {Kind: record.UserMessage}, {Kind: record.PeerMessage},
				{Kind: record.AssistantMessage}, {Kind: record.ToolCall}, {Kind: record.ToolError},
				{Kind: record.ChildReport}, {Kind: record.OperationOutput}, {Kind: record.OperationCheckpoint},
				{Text: text}, {Text: "quoted"}, {Text: "QUOTED"}, {From: boundary}, {Before: boundary},
				{From: boundary, Before: boundary.Add(time.Nanosecond)},
			}
			for _, handle := range []string{"start", "grand", "another", "send", "again", "missing"} {
				for _, kind := range []record.Kind{"", record.SessionItem, record.UserMessage, record.OperationCheckpoint, record.OperationOutput, record.ChildReport} {
					queries = append(queries, record.Query{Kind: kind, Handle: handle})
				}
			}
			for _, q := range queries {
				matches, err := owner.RecordFind(ctx, q)
				checkHostRestore(t, err)
				checkHostRestore(t, json.MarshalWrite(h, matches))
				for _, m := range matches {
					if seen[m.Locator] {
						continue
					}
					seen[m.Locator] = true
					for _, pageSize := range []int64{0, 7} {
						page, err := owner.RecordShow(ctx, m.Locator, pageSize)
						checkHostRestore(t, err)
						checkHostRestore(t, json.MarshalWrite(h, page))
					}
				}
			}
			if got := fmt.Sprintf("%x", h.Sum(nil)); got != want {
				t.Errorf("%s: %d locators; digest %s want %s", name, len(seen), got, want)
			}
		}
		const archived = "745571e5345c9eb062f2272e1c87ad5e6013a925ecfa17deced430ab6be2ebb1"
		verify("archive", s, archived)
		pack := func(id session.ID) string {
			path, err := store.ResolveSessionPath(id)
			checkHostRestore(t, err)
			content, err := os.ReadFile(path)
			checkHostRestore(t, err)
			f, err := os.Create(path + ".gz")
			checkHostRestore(t, err)
			z := gzip.NewWriter(f)
			_, err = z.Write(content)
			checkHostRestore(t, err)
			checkHostRestore(t, z.Close())
			checkHostRestore(t, f.Close())
			checkHostRestore(t, os.Remove(path))
			return path + ".gz"
		}
		pack(child)
		verify("gzip child, plain grandchild", s, archived)
		compressedGrand := pack(grand)
		verify("both gzip", s, archived)
		verify("fork", fork, "0cffa74d718e01bad25b2a7e08ebf30b50377e313feb284e1d3cbf41113cf836")
		if _, err := fork.RecordShow(ctx, record.Input(string(grand), 1, record.UserMessage), 0); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal("inherited start granted access", err)
		}
		time.Sleep(time.Second)
		again := indexOperation(t, "again", archivePlan{Version: 1, Action: "continue", Handle: "start", ParentID: s.ID, Rework: 1})
		checkHostRestore(t, store.AppendToolCallStatus(ctx, s.ID, sessionstore.ToolCallStatus{TurnID: "first", CallID: "again", Status: tool.CallStatus{WaitingFor: []operation.ID{again.ID}}, Operations: []operation.Operation{again}}))
		checkHostRestore(t, store.SaveOperation(ctx, s.ID, again))
		msg, err := json.Marshal(inbox.PeerMessage{Version: 1, Kind: "message", Sender: string(s.ID), Target: string(child), Handle: "start", Text: text, Rework: 1})
		checkHostRestore(t, err)
		checkHostRestore(t, store.AppendInput(ctx, child, inbox.Input{ID: "again", Kind: inbox.InputPeer, Payload: msg}))
		finish(1)
		e, err := store.ArchiveIndex(child)
		checkHostRestore(t, err)
		checkHostRestore(t, store.UpdateArchivedChild(ctx, e, operation.StatusCompleted, 1))
		const after = "92f9dc73679b73380d5c202742bdd3d92459cd32e0019c56ce067243d44a160a"
		verify("continue", s, after)
		for _, id := range []session.ID{s.ID, child, grand} {
			path, err := store.ResolveSessionPath(id)
			checkHostRestore(t, err)
			if err := os.Remove(path + ".record-index"); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
		}
		verify("deleted", s, after)
		// A broken gzip is not a never-started child, even with a warm index.
		info, err := os.Stat(compressedGrand)
		checkHostRestore(t, err)
		checkHostRestore(t, os.Truncate(compressedGrand, info.Size()-1))
		if _, err = s.RecordFind(ctx, record.Query{Handle: "grand"}); err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Fatal("corrupt gzip silently skipped", err)
		}
		if _, err = s.RecordShow(ctx, record.Input(string(grand), 1, record.UserMessage), 0); err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Fatal("corrupt gzip silently missed", err)
		}
	})
}

func TestRecordIndexArchiveHintIsNotAuthority(t *testing.T) {
	ctx := permission.WithPolicy(t.Context(), permission.Unrestricted())
	store, child := childArchiveFixture(t, operation.StatusCompleted, false, false, false)
	s := &Session{ID: "parent", store: store, ctx: ctx}
	checkHostRestore(t, store.AppendInput(ctx, child, input("private", "only while related")))
	archiveRecordChild(t, store, s.ID, "start")
	loc := record.Input(string(child), 2, record.UserMessage)
	_, err := s.RecordShow(ctx, loc, 0)
	checkHostRestore(t, err)
	// The archive entry, hash-derived child ID and initial intent still agree,
	// but the latest checkpoint no longer carries a valid start for this child.
	bad := indexOperation(t, "start", archivePlan{Version: 1, Action: "start", ParentID: s.ID, ChildID: "other"})
	checkHostRestore(t, store.SaveOperation(ctx, s.ID, bad))
	if _, err := s.RecordShow(ctx, loc, 0); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("stale lineage permitted", err)
	}
	if hits, err := s.RecordFind(ctx, record.Query{Handle: "start", Kind: record.UserMessage}); err != nil || len(hits) != 0 {
		t.Fatal(hits, err)
	}
}

func TestRecordIndexLiveGrandchildRoute(t *testing.T) {
	ctx := permission.WithPolicy(t.Context(), permission.Unrestricted())
	store, child := childArchiveFixture(t, operation.StatusCompleted, false, false, false)
	s := &Session{ID: "parent", ctx: ctx, store: store}
	grand := identity.ChildID(child, "grand")
	c, err := json.Marshal(struct {
		ParentID, ChildID session.ID
		OperationID       operation.ID
	}{child, grand, "grand"})
	checkHostRestore(t, err)
	_, err = store.CreateWithHostRecords(ctx, grand, sessionstore.HostRecord{Version: 1, Kind: "configuration", Configuration: c})
	checkHostRestore(t, err)
	checkHostRestore(t, store.AppendInput(ctx, grand, input("probe", "live")))
	direct := &Session{ID: grand, ctx: ctx, store: store}
	hits, err := direct.RecordFind(ctx, record.Query{Kind: record.UserMessage, Handle: "grand"})
	if err != nil || len(hits) != 1 {
		t.Fatal("configuration handle", hits, err)
	}
	loc := hits[0].Locator
	if store.RecordParentHint(grand) != child {
		t.Fatal("missing live route")
	}
	if _, err := s.RecordShow(ctx, loc, 0); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("configuration granted access", err)
	}
	checkHostRestore(t, store.AppendTurn(ctx, child, session.Turn{ID: "one", Type: session.TurnRegular}))
	start := indexOperation(t, "grand", archivePlan{Version: 1, Action: "start", ParentID: child})
	checkHostRestore(t, store.AppendToolCallStatus(ctx, child, sessionstore.ToolCallStatus{
		TurnID: "one", CallID: "call", Status: tool.CallStatus{WaitingFor: []operation.ID{start.ID}}, Operations: []operation.Operation{start},
	}))
	page, err := s.RecordShow(ctx, loc, 0)
	if err != nil || string(page.Bytes) != "live" {
		t.Fatal(page, err)
	}
}
