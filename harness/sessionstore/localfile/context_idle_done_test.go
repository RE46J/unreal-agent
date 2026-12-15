package localfile

import (
	"bytes"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
)

func reopenContextStore(t *testing.T, store *Store) *Store {
	t.Helper()
	reopened, err := New(store.directory)
	mustCheckpoint(t, err)
	return reopened
}

// A child whose work the harness accepted leaves one line for the parent's
// next request instead of waking it. Reading the report takes the line away.
func TestContextDoneWhileIdleKeepsTheAcceptedNotice(t *testing.T) {
	ctx := t.Context()
	store, id, _ := newRestoreFixture(t)
	var previous session.TurnID
	turn := func(key string) {
		t.Helper()
		next := session.TurnID(key)
		mustCheckpoint(t, store.AppendTurn(ctx, id, session.Turn{ID: next, PreviousTurnID: previous, Type: session.TurnRegular}))
		previous = next
	}
	respond := func() {
		t.Helper()
		mustCheckpoint(t, store.AppendModelResponse(ctx, id, sessionstore.ModelResponse{TurnID: previous, Response: llm.Response{Stop: llm.StopComplete}}))
	}
	end := func(handle operation.ID, title string) record.Locator {
		t.Helper()
		op, job := contextJob(t, store, id, handle, "SubagentStart", "subagent",
			childPlan{Action: "start", ParentID: string(id), Template: "fixture", Brief: childBrief{Title: title}})
		report := record.Address{Session: string(identity.ChildID(id, handle)), Kind: record.ChildReport, Sequence: 1, Handle: string(handle)}.Locator()
		job.Handle = mustContextJSON(t, childHandle{Version: 1, FinishLocator: report, Finish: &sessionstore.FinishRecord{
			Version: 1, OperationID: "finish", Result: sessionstore.FinishResult{Status: "completed", Summary: "fixture"},
		}})
		step, err := operation.UpdateRemoteJob(op, job, operation.StatusCompleted)
		mustCheckpoint(t, err)
		mustCheckpoint(t, store.SaveOperation(ctx, id, *step.Operation))
		return report
	}
	notice := func(handle operation.ID, accepted bool, text, key string, report record.Locator) {
		t.Helper()
		body := mustContextJSON(t, inbox.PeerMessage{Version: 1, Sender: string(identity.ChildID(id, handle)), Target: string(id),
			Handle: string(handle), Kind: "ended", AutoAccepted: accepted, Text: text, ReportLocator: report})
		mustCheckpoint(t, store.AppendInput(ctx, id, inbox.Input{ID: inbox.ID(key), Kind: inbox.InputPeer, Payload: body}))
	}
	review := func(handle operation.ID, by string) {
		t.Helper()
		mustCheckpoint(t, store.AppendHostRecord(ctx, id, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostChildReview,
			ChildReview: &sessionstore.ChildReview{InputID: inbox.ID("review:" + handle), Handle: string(handle),
				ChildID: string(identity.ChildID(id, handle)), Decision: "accept", By: by, Reason: "accepted"}}))
	}
	state := func(s *Store) contextstate.State {
		t.Helper()
		v, err := s.ContextState(ctx, id)
		mustCheckpoint(t, err)
		v.Session.ID = string(id)
		return v
	}

	const accepted, ordinary = operation.ID("accepted"), operation.ID("ordinary")
	report := end(accepted, "checked work")
	end(ordinary, "unchecked work")
	turn("before-notices")
	review(accepted, sessionstore.ReviewByHarness)
	const line = `Child accepted "checked work" passed the machine check and the harness accepted it: ` +
		"1 commit(s) ab12cd3, 2 changed file(s), `go test ./...` exit 0 in 3.4s. Report: subagent show accepted"
	notice(accepted, true, line, "ended:accepted", report)
	notice(ordinary, false, "Child ordinary ended: completed", "ended:ordinary", "")

	current := state(store)
	row, ok := current.DoneWhileIdle.Current[string(accepted)]
	if !ok || row.Handle != string(accepted) || row.Title != "checked work" || row.Report != report || row.Line != line {
		t.Fatalf("accepted notice did not leave its row: %+v", current.DoneWhileIdle)
	}
	if _, ok := current.DoneWhileIdle.Current[string(ordinary)]; ok {
		t.Fatalf("an ordinary ended notice left a row: %+v", current.DoneWhileIdle)
	}
	if got := current.Children.Settled[string(accepted)]; got.ReviewedBy != sessionstore.ReviewByHarness || got.Accept != contextstate.AcceptAccepted {
		t.Fatalf("child row lost the harness review: %+v", current.Children.Settled)
	}

	// The next turn offers the notice and the parent's response reads it.
	turn("offers-notice")
	respond()
	mustCheckpoint(t, store.AppendInput(ctx, id, inbox.Input{ID: "next-human", Kind: inbox.InputExternal, Payload: []byte(`"next work"`)}))
	read := state(store)
	if len(read.DoneWhileIdle.Current) != 0 || read.DoneWhileIdle.Processed.Count != 1 {
		t.Fatalf("reading the report kept the row: %+v", read.DoneWhileIdle)
	}
	if got := read.Children.Settled[string(accepted)]; got.ReviewedBy != sessionstore.ReviewByHarness {
		t.Fatalf("settled child lost the harness review: %+v", got)
	}

	// A restart rebuilds the same rows: none comes back and none doubles.
	before := mustContextJSON(t, read.Render(0))
	for _, s := range []*Store{store, reopenContextStore(t, store)} {
		if after := mustContextJSON(t, state(s).Render(0)); !bytes.Equal(before, after) {
			t.Fatalf("restore changed the state\nlive:  %s\nagain: %s", before, after)
		}
	}
}

// A notice the parent has not read yet survives a restart, and a later notice
// for the same child replaces its row instead of adding one.
func TestContextDoneWhileIdleSurvivesRestartWithoutDuplicates(t *testing.T) {
	ctx := t.Context()
	store, id, _ := newRestoreFixture(t)
	const handle = operation.ID("accepted")
	op, job := contextJob(t, store, id, handle, "SubagentStart", "subagent",
		childPlan{Action: "start", ParentID: string(id), Template: "fixture", Brief: childBrief{Title: "checked work"}})
	report := record.Address{Session: string(identity.ChildID(id, handle)), Kind: record.ChildReport, Sequence: 1, Handle: string(handle)}.Locator()
	job.Handle = mustContextJSON(t, childHandle{Version: 1, FinishLocator: report, Finish: &sessionstore.FinishRecord{
		Version: 1, OperationID: "finish", Result: sessionstore.FinishResult{Status: "completed", Summary: "fixture"},
	}})
	step, err := operation.UpdateRemoteJob(op, job, operation.StatusCompleted)
	mustCheckpoint(t, err)
	mustCheckpoint(t, store.SaveOperation(ctx, id, *step.Operation))
	for _, text := range []string{"first notice", "second notice"} {
		body := mustContextJSON(t, inbox.PeerMessage{Version: 1, Sender: string(identity.ChildID(id, handle)), Target: string(id),
			Handle: string(handle), Kind: "ended", AutoAccepted: true, Text: text, ReportLocator: report})
		mustCheckpoint(t, store.AppendInput(ctx, id, inbox.Input{ID: inbox.ID("ended:" + text), Kind: inbox.InputPeer, Payload: body}))
	}
	state := func(s *Store) contextstate.State {
		t.Helper()
		v, err := s.ContextState(ctx, id)
		mustCheckpoint(t, err)
		v.Session.ID = string(id)
		return v
	}
	live := state(store)
	if len(live.DoneWhileIdle.Current) != 1 || live.DoneWhileIdle.Current[string(handle)].Line != "second notice" {
		t.Fatalf("repeated notices did not replace the row: %+v", live.DoneWhileIdle)
	}
	if after := state(reopenContextStore(t, store)); !bytes.Equal(mustContextJSON(t, live.Render(0)), mustContextJSON(t, after.Render(0))) {
		t.Fatal("restore changed the accepted notice")
	}
}
