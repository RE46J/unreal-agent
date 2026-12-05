package localfile

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/tool/observed"
)

type analysisReplayFixture struct {
	cursor    AnalysisCursor
	resets    int
	header    session.Session
	items     []sessionstore.Item
	offsets   []int64
	ops       []operation.Operation
	updates   []operation.Operation
	order     []string
	positions map[operation.ID]int
}

func (r *analysisReplayFixture) read(ctx context.Context, s *Store, id session.ID) error {
	return s.ReadAnalysis(ctx, id, &r.cursor, func(header session.Session) {
		r.resets++
		r.header = header
		r.items, r.ops, r.updates, r.offsets = nil, nil, nil, nil
		r.positions = make(map[operation.ID]int)
		r.order = []string{"reset"}
	}, func(item sessionstore.Item, offset int64) {
		r.items = append(r.items, item)
		r.offsets = append(r.offsets, offset)
		r.order = append(r.order, fmt.Sprintf("item:%d", item.Sequence))
	}, func(op operation.Operation) {
		r.updates = append(r.updates, op)
		r.order = append(r.order, fmt.Sprintf("op:%s:%s", op.ID, op.Status))
		if i, ok := r.positions[op.ID]; ok {
			r.ops[i] = op
		} else {
			r.positions[op.ID] = len(r.ops)
			r.ops = append(r.ops, op)
		}
	})
}

// Check history and checkpoint values independently against ordinary Session
// restore, and analysis-only facts against the recorded f13bc0c fixture.
func (r *analysisReplayFixture) compare(t *testing.T, s *Store, id session.ID, wantFacts string) {
	t.Helper()
	want, items, ops, err := s.ReadSnapshot(t.Context(), id)
	mustCheckpoint(t, err)
	if r.header != want.Session || !reflect.DeepEqual(r.items, items) || !reflect.DeepEqual(r.ops, ops) {
		t.Fatalf("prefix mismatch: header %v / %v, items %d / %d, operations %v / %v", r.header, want.Session, len(r.items), len(items), analysisOperationIDs(r.ops), analysisOperationIDs(ops))
	}
	facts, err := json.Marshal(r.cursor.ContextFacts(), json.Deterministic(true))
	mustCheckpoint(t, err)
	if string(facts) != wantFacts {
		t.Fatalf("ContextFacts mismatch\n got: %s\nwant: %s", facts, wantFacts)
	}
}

func analysisOperationIDs(ops []operation.Operation) []operation.ID {
	var ids []operation.ID
	for _, op := range ops {
		ids = append(ids, op.ID)
	}
	return ids
}

func appendAnalysisBytes(t *testing.T, path string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	mustCheckpoint(t, err)
	_, err = f.Write(data)
	mustCheckpoint(t, errors.Join(err, f.Close()))
}

// Indexed by the count of complete lines, including the header. Each
// changed row replaces the last row at that sequence or adds a new one.
// The values came from f13bc0c's full analysis of each committed prefix.
var analysisFactCuts = [...]struct {
	through int
	row     string
}{
	{}, // incomplete header (checked separately)
	{0, ""},
	{1, ""},
	{2, `{"After":2,"Events":{"request":1}}`},
	{3, ""},
	{4, ""},
	{5, `{"After":5,"Events":{"child":1}}`},
	{6, `{"After":6,"Events":{"child":1,"recent_event":1}}`},
	{7, `{"After":7,"Events":{"question_to_user":1,"wait":1}}`},
	{7, `{"After":7,"Events":{"approval":1,"child":1,"question_to_user":1,"wait":1}}`},
	{8, ""},
	{9, ""},
	{10, `{"After":10,"Events":{"boundary":1},"Pending":{"UserQuestions":2,"ChildQuestions":1,"Approvals":2}}`},
	{11, `{"After":11,"Events":{"wait":1}}`},
	{12, ""},
	{13, `{"After":13,"Events":{"child":1,"recent_event":1}}`},
	{13, `{"After":13,"Events":{"child":2,"recent_event":1}}`},
	{14, ""},
	{14, `{"After":14,"Events":{"approval":1,"recent_event":1}}`},
	{15, ""},
	{16, `{"After":16,"Events":{"window_rebuilt":1},"Pending":{"UserQuestions":1,"ChildQuestions":1,"Approvals":1}}`},
	{17, ""},
	{18, ""},
	{18, `{"After":18,"Events":{"wait":1}}`},
	{19, ""},
	{20, ""},
	{20, `{"After":20,"Events":{"approval":1,"artifact":1,"child":1,"recent_event":1}}`},
	{21, ""},
	{22, `{"After":22,"Events":{"child_report_seen":1}}`},
	{23, ""},
	{24, ""},
	{25, ""},
	{26, ""},
	{27, `{"After":27,"Events":{"child_report_seen":1}}`},
	{28, `{"After":28,"Events":{"child":1}}`},
	{29, `{"After":29,"Events":{"boundary":1},"Pending":{"UserQuestions":1,"ChildQuestions":0,"Approvals":0}}`},
}

func expectedAnalysisFactsAtCut(t *testing.T, lines int) string {
	t.Helper()
	if lines < 1 || lines >= len(analysisFactCuts) {
		t.Fatalf("no fixed expectation for prefix with %d records", lines)
	}
	var rows []string
	var lastAfter int
	for _, cut := range analysisFactCuts[1 : lines+1] {
		if cut.row == "" {
			continue
		}
		if len(rows) > 0 && lastAfter == cut.through {
			rows[len(rows)-1] = cut.row
		} else {
			rows = append(rows, cut.row)
		}
		lastAfter = cut.through
	}
	return fmt.Sprintf(`{"Through":%d,"Rows":[%s]}`, analysisFactCuts[lines].through, strings.Join(rows, ","))
}

func TestReadAnalysisMatchesCanonicalReplayAtEveryCut(t *testing.T) {
	ctx := t.Context()
	s, err := New(t.TempDir())
	mustCheckpoint(t, err)
	const id session.ID = "analysis-root"
	_, err = s.Create(ctx, id)
	mustCheckpoint(t, err)
	var previous session.TurnID
	turn := func(key string, batch bool) {
		t.Helper()
		next := session.TurnID(key)
		mustCheckpoint(t, s.AppendTurn(ctx, id, session.Turn{ID: next, PreviousTurnID: previous, Type: session.TurnRegular, BatchInputs: batch}))
		previous = next
	}
	resp := func(text string, failure *llm.Failure) {
		t.Helper()
		r := llm.Response{Failure: failure, Stop: llm.StopComplete, Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: text}}}}
		mustCheckpoint(t, s.AppendModelResponse(ctx, id, sessionstore.ModelResponse{TurnID: previous, Response: r}))
	}
	explicit := func(key string, kind contextstate.EventKind, value any) {
		t.Helper()
		e, err := contextstate.NewEvent(key, kind, value)
		mustCheckpoint(t, err)
		_, err = s.AppendContextEvent(ctx, id, e)
		mustCheckpoint(t, err)
	}
	host := func(r sessionstore.HostRecord) {
		t.Helper()
		r.Version = 1
		mustCheckpoint(t, s.AppendHostRecord(ctx, id, r))
	}
	boundary := func(kind string) sessionstore.Sequence {
		t.Helper()
		return mustAnalysisHostBoundary(t, s, id, kind)
	}
	peer := func(handle, key, kind, text string, deferred bool) {
		t.Helper()
		message := inbox.PeerMessage{Version: 1, Sender: string(identity.ChildID(id, operation.ID(handle))), Target: string(id), Handle: handle, Kind: kind, Text: text}
		mustCheckpoint(t, s.AppendInput(ctx, id, inbox.Input{ID: inbox.ID(key), Kind: inbox.InputPeer, Payload: mustContextJSON(t, message), Deferred: deferred}))
	}
	checkpoint := func(op operation.Operation, job operation.RemoteJobState, status operation.Status) operation.Operation {
		t.Helper()
		step, err := operation.UpdateRemoteJob(op, job, status)
		mustCheckpoint(t, err)
		mustCheckpoint(t, s.SaveOperation(ctx, id, *step.Operation))
		return *step.Operation
	}
	status := func(call string, ops ...operation.Operation) {
		t.Helper()
		mustCheckpoint(t, s.AppendToolCallStatus(ctx, id, sessionstore.ToolCallStatus{
			TurnID: previous, CallID: call, Status: tool.CallStatus{WaitingFor: analysisOperationIDs(ops)}, Operations: ops,
		}))
	}

	// One explicit event deliberately claims the next derived ID. It changes
	// pending state but must not be counted again when the source is replayed.
	target := record.Input(string(id), 2, record.UserMessage)
	recentID := fmt.Sprintf("fact:%s:%s:user_message::U1", target, contextstate.RecentObserved)
	explicit(recentID, contextstate.QuestionChanged, contextstate.Question{ID: "explicit", Status: contextstate.QuestionOpen})
	mustCheckpoint(t, s.AppendInput(ctx, id, inbox.Input{ID: "human", Kind: inbox.InputExternal, Payload: []byte(`"hello"`)}))
	turn("first", false)
	const child = "child-op"
	childOp, childJob := contextJob(t, s, id, child, "SubagentStart", "subagent", childPlan{Action: "start", ParentID: string(id), Text: "hello\nwork"})
	host(sessionstore.HostRecord{Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{Kind: "child_start", ID: child, Model: "test"}})
	peer(child, "question-one", "message", "work?", false)
	resp(strings.Repeat("large assistant body\n", 9000)+"【要確認】 fixture?", &llm.Failure{Code: "test_failure"})
	childJob.Handle = mustContextJSON(t, childHandle{Version: 1, Approvals: []childApproval{{ID: "one", Tool: "test"}}})
	childOp = checkpoint(childOp, childJob, operation.StatusAwaiting)
	explicit("approval:explicit", contextstate.ApprovalChanged, contextstate.Approval{ID: "other", Handle: child})
	explicit("wait:explicit", contextstate.WaitChanged, contextstate.WaitUpdate{Wait: contextstate.Wait{ID: string(childOp.ID), Kind: contextstate.WaitChildCompletion}})
	pendingBefore := boundary("summary")
	turn("send", false)
	sendOp, sendJob := contextJob(t, s, id, "send-one", "SubagentSend", "subagent", childPlan{Action: "send", ParentID: string(id), Handle: child})
	peer(child, "question-two", "message", "another?", false)
	sendJob.TerminalResult = "Subagent send acknowledged"
	checkpoint(sendOp, sendJob, operation.StatusCompleted)
	approveOp, approveJob := contextJob(t, s, id, "approve-one", "SubagentApprove", "subagent", childPlan{Action: "approve", ParentID: string(id), Handle: child, Request: "one", Allow: true})
	checkpoint(approveOp, approveJob, operation.StatusCompleted)
	explicit("question:answered", contextstate.QuestionChanged, contextstate.Question{ID: "explicit", Status: contextstate.QuestionAnswered})
	pendingAfter := boundary(sessionstore.ContextWindowBoundary)
	resp("offer no reports yet", nil)

	// A duplicate status contributes its receipt to the item/observer but it
	// must not replace the canonical awaiting operation (also test legacy
	// Bash footer before Finish, with exact whitespace normalization).
	ready := validOperation("read-report", operation.StatusReady)
	status("duplicate", ready)
	awaiting := ready
	awaiting.Status = operation.StatusAwaiting
	mustCheckpoint(t, s.SaveOperation(ctx, id, awaiting))
	stale := ready
	stale.Status = operation.StatusCompleted
	status("duplicate", stale)
	finish := sessionstore.FinishRecord{Version: 1, OperationID: "finish", Result: sessionstore.FinishResult{
		Status: "completed", Summary: "done", ChangedFiles: []string{"a.go", "a.go"}, Tests: []string{"written", "run"},
	}}
	footer := "=== child-op\ndetail not shown\nchanged files:\n  - a.go\n  - a.go\ntests:\n  - written\n  - run\nblockers: none  \n"
	if value, err := operation.NewValueSpec(mustContextJSON(t, observed.Result{Tool: "Bash", Content: footer})); err != nil {
		t.Fatal(err)
	} else {
		status("duplicate", operation.Operation{ID: "receipt-only", Type: value.Type, Version: value.Version, State: value.State, Status: operation.StatusCompleted})
	}
	childJob.Handle = mustContextJSON(t, childHandle{Version: 1, Finish: &finish})
	checkpoint(childOp, childJob, operation.StatusCompleted)
	turn("delivery-via-exact-footer", false)
	resp("saw report", nil)

	// A deferred peer is not offered during a continuation until the batch
	// boundary, and a successful response is required to acknowledge it.
	peer("other", "ended:other", "ended", "complete", true)
	turn("relay", true)
	resp("failed to acknowledge", &llm.Failure{Code: "temporary"})
	turn("retry", false)
	resp("acknowledged", nil)
	host(sessionstore.HostRecord{Kind: sessionstore.HostChildReview, ChildReview: &sessionstore.ChildReview{InputID: "review", Handle: child, ChildID: string(identity.ChildID(id, child)), Decision: "accept"}})
	boundary("summary")

	encoded, err := s.readRecord(id)
	mustCheckpoint(t, err)
	var all analysisReplayFixture
	mustCheckpoint(t, all.read(ctx, s, id))
	all.compare(t, s, id, expectedAnalysisFactsAtCut(t, bytes.Count(encoded, []byte{'\n'})))
	facts := all.cursor.ContextFacts()
	if pending := analysisFactAt(t, facts, pendingBefore).Pending; *pending != (contextstate.PendingCounts{UserQuestions: 2, ChildQuestions: 1, Approvals: 2}) {
		t.Fatalf("pre-boundary pending = %+v", pending)
	}
	if pending := analysisFactAt(t, facts, pendingAfter).Pending; *pending != (contextstate.PendingCounts{UserQuestions: 1, ChildQuestions: 1, Approvals: 1}) {
		t.Fatalf("post-send boundary pending = %+v", pending)
	}
	if row := analysisFactAt(t, facts, 2); row.Events[contextstate.RequestChanged] != 1 || row.Events[contextstate.RecentObserved] != 0 {
		t.Fatalf("explicit event was counted or failed to deduplicate: %+v", row)
	}
	if _, exists := all.positions["receipt-only"]; exists {
		t.Fatal("duplicate status phantom operation became canonical")
	}
	seen := int64(0)
	for _, row := range facts.Rows {
		seen += row.Events[contextstate.ChildReportSeen]
	}
	if seen != 2 {
		t.Fatalf("derived report acknowledgement count = %d, want footer and deferred peer", seen)
	}

	for _, mode := range []string{"every_record", "variable_chunks"} {
		t.Run(mode, func(t *testing.T) {
			dst, err := New(t.TempDir())
			mustCheckpoint(t, err)
			path := dst.sessionPath(id)
			mustCheckpoint(t, os.WriteFile(path, nil, 0600))
			var streamed analysisReplayFixture
			for lo, i := 0, 0; lo < len(encoded); i++ {
				lineLength := bytes.IndexByte(encoded[lo:], '\n') + 1
				n := lineLength
				if mode == "variable_chunks" {
					n = min(len(encoded)-lo, (i*7919)%13031+1)
				} else if i%2 == 1 && lineLength > 1 {
					// End in a partial line and finish it in the next read.
					n = lineLength / 2
				}
				appendAnalysisBytes(t, path, encoded[lo:lo+n])
				lo += n
				err := streamed.read(ctx, dst, id)
				if !bytes.ContainsRune(encoded[:lo], '\n') {
					if err == nil || streamed.cursor.ContextFacts() != nil || streamed.resets != 0 {
						t.Fatalf("accepted incomplete header: %v", err)
					}
					continue
				}
				mustCheckpoint(t, err)
				streamed.compare(t, dst, id, expectedAnalysisFactsAtCut(t, bytes.Count(encoded[:lo], []byte{'\n'})))
			}
			if streamed.resets != 1 || !reflect.DeepEqual(streamed.order, all.order) || !reflect.DeepEqual(streamed.updates, all.updates) {
				t.Fatalf("cut-dependent callbacks: resets=%d events=%d want=%d", streamed.resets, len(streamed.order), len(all.order))
			}
		})
	}
}

func analysisFactAt(t *testing.T, facts *sessionstore.ContextFacts, after sessionstore.Sequence) sessionstore.ContextFactCounts {
	t.Helper()
	for _, row := range facts.Rows {
		if row.After == after {
			return row
		}
	}
	t.Fatalf("missing facts row at %d", after)
	return sessionstore.ContextFactCounts{}
}

func mustAnalysisHostBoundary(t *testing.T, s *Store, id session.ID, kind string) sessionstore.Sequence {
	t.Helper()
	context := &sessionstore.ContextRecord{Kind: kind}
	if kind == sessionstore.ContextWindowBoundary {
		context.Window = &sessionstore.WindowBoundary{AfterTokens: 50}
	}
	item, err := s.AppendHostRecordRecorded(t.Context(), id, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostContext, Context: context})
	mustCheckpoint(t, err)
	return item.Sequence
}

func TestReadAnalysisOperationOnlySuffixMergesAtSameAfter(t *testing.T) {
	ctx := t.Context()
	s, id, _ := newRestoreFixture(t)
	cfg := mustContextJSON(t, struct {
		ParentID, ChildID session.ID
		OperationID       operation.ID
	}{"parent", id, "handle"})
	mustCheckpoint(t, s.AppendHostRecord(ctx, id, sessionstore.HostRecord{Version: 1, Kind: "configuration", Configuration: cfg}))
	op, job := contextJob(t, s, id, "write", "write", "native_file", map[string]string{"path": "file.md"})
	after := mustAnalysisHostBoundary(t, s, id, sessionstore.ContextWindowBoundary)
	var r analysisReplayFixture
	mustCheckpoint(t, r.read(ctx, s, id))
	r.compare(t, s, id, `{"Through":6,"Rows":[{"After":6,"Events":{"window_rebuilt":1},"Pending":{"UserQuestions":0,"ChildQuestions":0,"Approvals":0}}]}`)
	factsAfterStatus := map[operation.Status]string{
		operation.StatusAwaiting:  `{"Through":6,"Rows":[{"After":6,"Events":{"wait":1,"window_rebuilt":1},"Pending":{"UserQuestions":0,"ChildQuestions":0,"Approvals":0}}]}`,
		operation.StatusCompleted: `{"Through":6,"Rows":[{"After":6,"Events":{"artifact":1,"recent_event":1,"wait":2,"window_rebuilt":1},"Pending":{"UserQuestions":0,"ChildQuestions":0,"Approvals":0}}]}`,
	}
	for _, status := range []operation.Status{operation.StatusAwaiting, operation.StatusCompleted} {
		job.Handle = []byte(`{"mutation":{"targets":[{"path":"file.md","code":"applied"}]}}`)
		step, err := operation.UpdateRemoteJob(op, job, status)
		mustCheckpoint(t, err)
		step.Operation.Permission = &permission.Decision{State: "full_access"}
		mustCheckpoint(t, s.SaveOperation(ctx, id, *step.Operation))
		mustCheckpoint(t, r.read(ctx, s, id))
		r.compare(t, s, id, factsAfterStatus[status])
	}
	row := analysisFactAt(t, r.cursor.ContextFacts(), after)
	if r.cursor.ContextFacts().Through != after || row.Pending == nil || row.Events[contextstate.WindowRebuilt] != 1 ||
		row.Events[contextstate.WaitChanged] != 2 || row.Events[contextstate.ArtifactChanged] != 1 || row.Events[contextstate.RecentObserved] != 1 {
		t.Fatalf("op-only suffix failed to merge: through %d row %+v", r.cursor.ContextFacts().Through, row)
	}
	updates := r.updates[len(r.updates)-3:]
	if updates[0].Status != operation.StatusReady || updates[1].Status != operation.StatusAwaiting || updates[2].Status != operation.StatusCompleted {
		t.Fatalf("wrong operation visitor order: %v, %v, %v", updates[0].Status, updates[1].Status, updates[2].Status)
	}
}

func TestReadAnalysisForkReplacementTruncationAndArchive(t *testing.T) {
	ctx := t.Context()
	s, err := New(t.TempDir())
	mustCheckpoint(t, err)
	const parent, child, leaf session.ID = "analysis-parent", "analysis-child", "analysis-leaf"
	_, err = s.Create(ctx, parent)
	mustCheckpoint(t, err)
	branch := func(id session.ID, prefix, next session.TurnID) {
		t.Helper()
		mustCheckpoint(t, s.AppendTurn(ctx, id, session.Turn{ID: next, PreviousTurnID: prefix, Type: session.TurnRegular}))
		mustCheckpoint(t, s.AppendModelResponse(ctx, id, sessionstore.ModelResponse{TurnID: next, Response: llm.Response{Output: []llm.Item{{Type: llm.ItemMessage,
			Data: llm.Message{Role: llm.RoleAssistant, Text: "【要確認】 " + string(next)},
		}}}}))
		op := validOperation(operation.ID(next)+"-op", operation.StatusReady)
		mustCheckpoint(t, s.AppendToolCallStatus(ctx, id, sessionstore.ToolCallStatus{TurnID: next, CallID: "call", Status: tool.CallStatus{WaitingFor: []operation.ID{op.ID}}, Operations: []operation.Operation{op}}))
	}
	branch(parent, "", "parent-turn")
	_, err = s.Fork(ctx, child, parent, "parent-turn")
	mustCheckpoint(t, err)
	branch(child, "parent-turn", "child-turn")
	_, err = s.Fork(ctx, leaf, child, "child-turn")
	mustCheckpoint(t, err)
	initial, err := s.readRecord(leaf)
	mustCheckpoint(t, err)
	branch(leaf, "child-turn", "leaf-turn")
	mustAnalysisHostBoundary(t, s, leaf, "summary")
	var r analysisReplayFixture
	mustCheckpoint(t, r.read(ctx, s, leaf))
	r.compare(t, s, leaf, `{"Through":12,"Rows":[{"After":10,"Events":{"question_to_user":1}},{"After":12,"Events":{"boundary":1},"Pending":{"UserQuestions":1,"ChildQuestions":0,"Approvals":0}}]}`)
	if r.resets != 1 || len(r.updates) != 1 || len(r.cursor.ContextFacts().Rows) != 2 || r.updates[0].ID != "leaf-turn-op" {
		t.Fatalf("inherited items observed: resets=%d updates=%v facts=%+v", r.resets, analysisOperationIDs(r.updates), r.cursor.ContextFacts())
	}
	mustCheckpoint(t, os.Truncate(s.sessionPath(leaf), int64(len(initial))))
	mustCheckpoint(t, r.read(ctx, s, leaf))
	r.compare(t, s, leaf, `{"Through":8,"Rows":[]}`)
	if r.resets != 2 || len(r.updates) != 0 || len(r.cursor.ContextFacts().Rows) != 0 {
		t.Fatalf("truncation left old owned or inherited facts: resets=%d, updates=%d, facts=%+v", r.resets, len(r.updates), r.cursor.ContextFacts())
	}
	const replacedFacts = `{"Through":3,"Rows":[{"After":2,"Events":{"question_to_user":1}}]}`
	_, err = s.Create(ctx, leaf) // replaces the inode, retaining the Session ID
	mustCheckpoint(t, err)
	branch(leaf, "", "replacement-turn")
	appendAnalysisBytes(t, s.sessionPath(leaf), []byte(`{"incomplete":`))
	mustCheckpoint(t, r.read(ctx, s, leaf))
	r.compare(t, s, leaf, replacedFacts)
	if r.resets != 3 || r.updates[0].ID != "replacement-turn-op" {
		t.Fatalf("replacement did not invalidate canonical prefix: %d, %v", r.resets, analysisOperationIDs(r.updates))
	}
	entry := ArchiveEntry{ChildID: leaf, ParentID: child, OperationID: "leaf-start", Status: operation.StatusCompleted}
	moved, err := s.ArchiveChild(ctx, entry)
	if err != nil || !moved {
		t.Fatal(moved, err)
	}
	callbacks := len(r.order)
	mustCheckpoint(t, r.read(ctx, s, leaf))
	r.compare(t, s, leaf, replacedFacts)
	if len(r.order) != callbacks || r.resets != 3 {
		t.Fatal("archive rename reset an unchanged inode")
	}
	var archived analysisReplayFixture
	mustCheckpoint(t, archived.read(ctx, s, leaf))
	archived.compare(t, s, leaf, replacedFacts)
}

func TestReadAnalysisErrorsKeepSuccessfulPrefix(t *testing.T) {
	ctx := t.Context()
	s, id, _ := newRestoreFixture(t)
	var r analysisReplayFixture
	mustCheckpoint(t, r.read(ctx, s, id))
	before, err := s.readRecord(id)
	mustCheckpoint(t, err)
	prev := r.cursor.ContextFacts().Through
	order := len(r.order)
	if err := r.read(ctx, s, "missing"); !errors.Is(err, fs.ErrNotExist) || r.cursor.ContextFacts().Through != prev || len(r.order) != order {
		t.Fatalf("open failure lost prefix: %v", err)
	}

	mustCheckpoint(t, s.AppendInput(ctx, id, inbox.Input{ID: "valid-tail", Kind: inbox.InputExternal, Payload: []byte(`"next"`)}))
	valid, err := s.readRecord(id)
	mustCheckpoint(t, err)
	appendAnalysisBytes(t, s.sessionPath(id), []byte("{\n"))
	if err := r.read(ctx, s, id); err == nil || r.cursor.ContextFacts().Through != prev+1 || len(r.order) != order+1 || r.cursor.log.offset != int64(len(valid)) {
		t.Fatalf("invalid suffix advanced the cursor: %v offset=%d, want %d", err, r.cursor.log.offset, len(valid))
	}
	if err := r.read(ctx, s, id); err == nil || len(r.order) != order+1 {
		t.Fatalf("retry delivered invalid or already accepted callbacks: %v, events=%v", err, r.order)
	}

	mustCheckpoint(t, publishFile(s.directory, s.sessionPath(id), []byte("{}\n")))
	if err := r.read(ctx, s, id); err == nil || len(r.order) != order+1 || r.resets != 1 || r.cursor.ContextFacts().Through != prev+1 {
		t.Fatalf("invalid replacement header reset the valid prefix: %v", err)
	}
	mustCheckpoint(t, publishFile(s.directory, s.sessionPath(id), before))
	mustCheckpoint(t, r.read(ctx, s, id))
	r.compare(t, s, id, `{"Through":3,"Rows":[]}`)
	if r.resets != 2 {
		t.Fatalf("restored header did not reset: %d", r.resets)
	}

	mustCheckpoint(t, publishFile(s.directory, s.sessionPath(id), valid))
	cancelled, cancel := context.WithCancel(ctx)
	var cursor AnalysisCursor
	items := 0
	err = s.ReadAnalysis(cancelled, id, &cursor, nil, func(sessionstore.Item, int64) { items++; cancel() }, nil)
	if !errors.Is(err, context.Canceled) || cursor.ContextFacts().Through != 1 || items != 1 {
		t.Fatalf("cancel did not stop at the next record: %v, through=%d events=%d", err, cursor.ContextFacts().Through, items)
	}
	mustCheckpoint(t, s.ReadAnalysis(ctx, id, &cursor, func(session.Session) { t.Error("reset after cancellation") }, func(sessionstore.Item, int64) { items++ }, nil))
	if cursor.ContextFacts().Through != prev+1 || items != int(prev+1) {
		t.Fatalf("cancel retry skipped or replayed accepted items: through=%d events=%d", cursor.ContextFacts().Through, items)
	}

	mustCheckpoint(t, r.read(ctx, s, id))
	// A shrunken, invalid header followed by a larger repair of the same
	// inode must not resume from the old byte offset.
	mustCheckpoint(t, os.WriteFile(s.sessionPath(id), []byte("{}\n"), 0600))
	if err := r.read(ctx, s, id); err == nil || r.resets != 3 || r.cursor.ContextFacts().Through != prev+1 {
		t.Fatalf("invalid shrunken header reset prefix: %v", err)
	}
	mustCheckpoint(t, os.WriteFile(s.sessionPath(id), valid, 0600))
	mustCheckpoint(t, r.read(ctx, s, id))
	r.compare(t, s, id, `{"Through":4,"Rows":[{"After":4,"Events":{"recent_event":1,"request":1}}]}`)
	if r.resets != 4 {
		t.Fatalf("same-inode repair skipped reset: %d", r.resets)
	}
}

// Keep valid noncanonical envelopes in the same replay contract, including
// reordered item fields and an escaped Kind in a historical fork marker.
func TestReadAnalysisForkLookaheadFallback(t *testing.T) {
	s, err := New(t.TempDir())
	mustCheckpoint(t, err)
	const id session.ID = "analysis-legacy"
	_, err = s.Create(t.Context(), id)
	mustCheckpoint(t, err)
	fork := []byte(`{"data":{"Item":{"Data":{"ParentID":"parent","PreviousTurnID":"turn"},"Kind":"f\u006frk","RecordedAt":"2026-01-01T00:00:00Z","Sequence":1}},"type":"item"}` + "\n")
	appendAnalysisBytes(t, s.sessionPath(id), fork)
	var r analysisReplayFixture
	mustCheckpoint(t, r.read(t.Context(), s, id))
	r.compare(t, s, id, `{"Through":1,"Rows":[]}`)
	if len(r.items) != 1 || r.items[0].Kind != sessionstore.ItemFork {
		t.Fatalf("fork not replayed: %v", r.items)
	}
}

func TestReadAnalysisRejectsInvalidRecordsWithoutMutation(t *testing.T) {
	ctx := t.Context()
	s, id, _ := newRestoreFixture(t)
	turn := session.Turn{ID: "turn", Type: session.TurnRegular}
	mustCheckpoint(t, s.AppendTurn(ctx, id, turn))
	initial := validOperation("canonical", operation.StatusReady)
	status := sessionstore.ToolCallStatus{TurnID: turn.ID, CallID: "call", Status: tool.CallStatus{WaitingFor: []operation.ID{initial.ID}}}
	status.Operations = []operation.Operation{initial}
	mustCheckpoint(t, s.AppendToolCallStatus(ctx, id, status))
	awaiting := initial
	awaiting.Status = operation.StatusAwaiting
	mustCheckpoint(t, s.SaveOperation(ctx, id, awaiting))
	encoded, err := s.readRecord(id)
	mustCheckpoint(t, err)
	var r analysisReplayFixture
	mustCheckpoint(t, r.read(ctx, s, id))
	after := r.cursor.ContextFacts().Through
	nextItem := func(kind sessionstore.ItemKind, value any) []byte {
		return mustRecord(t, recordItem, itemRecord{Item: sessionstore.Item{Kind: kind, Data: value, Sequence: after + 1, RecordedAt: stateUpdatedAt}})
	}
	invalidOperation := initial
	invalidOperation.Version++
	invalidEvent := contextstate.Event{ID: "invalid", Kind: contextstate.ChildChanged, Version: contextstate.Version, Data: []byte(`"not a child"`)}
	cases := []struct {
		name string
		line []byte
	}{
		{"invalid_turn", nextItem(sessionstore.ItemTurn, session.Turn{ID: "wrong-previous"})},
		{"invalid_operation", mustRecord(t, recordOperation, operationRecord{Operation: invalidOperation})},
		{"invalid_explicit", nextItem(sessionstore.ItemContextEvent, invalidEvent)},
		{"post_checkpoint_fork", nextItem(sessionstore.ItemFork, sessionstore.Fork{ParentID: "parent", PreviousTurnID: turn.ID})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			appendAnalysisBytes(t, s.sessionPath(id), tc.line)
			oldOrder := len(r.order)
			for range 2 {
				if err := r.read(ctx, s, id); err == nil || r.cursor.ContextFacts().Through != after || len(r.order) != oldOrder {
					t.Fatalf("invalid suffix mutated projection: %v facts=%+v", err, r.cursor.ContextFacts())
				}
			}
			var fresh AnalysisCursor
			if err := s.ReadAnalysis(ctx, id, &fresh, nil, nil, nil); err == nil {
				t.Fatal("accepted invalid suffix on first read")
			}
			if _, _, _, err := s.ReadSnapshot(ctx, id); err == nil {
				t.Fatal("fixture is not invalid in canonical replay")
			}
			mustCheckpoint(t, os.Truncate(s.sessionPath(id), int64(len(encoded))))
			mustCheckpoint(t, r.read(ctx, s, id))
			r.compare(t, s, id, `{"Through":5,"Rows":[{"After":5,"Events":{"wait":1}}]}`)
		})
	}
	// The failed event did not reserve its ID or consume the next sequence.
	event := invalidEvent
	event.Data = mustContextJSON(t, contextstate.ChildUpdate{Child: contextstate.Child{Handle: "valid", State: contextstate.ChildAsked,
		UnansweredQuestions: []record.Locator{record.Item(string(id), uint64(after))}}})
	_, err = s.AppendContextEvent(ctx, id, event)
	mustCheckpoint(t, err)
	boundary := mustAnalysisHostBoundary(t, s, id, "summary")
	mustCheckpoint(t, r.read(ctx, s, id))
	r.compare(t, s, id, `{"Through":7,"Rows":[{"After":5,"Events":{"wait":1}},{"After":7,"Events":{"boundary":1},"Pending":{"UserQuestions":0,"ChildQuestions":1,"Approvals":0}}]}`)
	if got := analysisFactAt(t, r.cursor.ContextFacts(), boundary).Pending.ChildQuestions; got != 1 {
		t.Fatalf("repaired explicit event was not applied: %d", got)
	}
}

func TestReadAnalysisItemUsesObservedPrefix(t *testing.T) {
	ctx := t.Context()
	s, err := New(t.TempDir())
	mustCheckpoint(t, err)
	const id session.ID = "analysis-offsets"
	_, err = s.Create(ctx, id)
	mustCheckpoint(t, err)
	usage := llm.Usage{Raw: []byte(`{"provider_body":["synthetic",123]}`), InputTokens: 12}
	mustCheckpoint(t, s.AppendHostRecord(ctx, id, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity,
		Activity: &llm.ActivityRecord{Kind: "model_usage", Usage: &usage}}))
	mustCheckpoint(t, s.AppendHostRecord(ctx, id, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostContext,
		Context: &sessionstore.ContextRecord{Kind: "conversation", Conversation: &llm.ConversationRecord{Phase: "compact", Usage: &usage}}}))
	var r analysisReplayFixture
	mustCheckpoint(t, r.read(ctx, s, id))
	check := func() {
		t.Helper()
		for i, offset := range r.offsets {
			got, err := s.ReadAnalysisItem(ctx, id, &r.cursor, offset)
			if err != nil || !reflect.DeepEqual(got, r.items[i]) {
				t.Fatalf("item %d at byte %d differs from visitor: %v", i, offset, err)
			}
		}
	}
	check()
	for i, item := range r.items {
		host := item.Data.(sessionstore.HostRecord)
		var raw []byte
		if host.Activity != nil {
			raw = host.Activity.Usage.Raw
		} else {
			raw = host.Context.Conversation.Usage.Raw
		}
		if !bytes.Equal(raw, usage.Raw) {
			t.Fatalf("Raw at byte %d = %s, want %s", r.offsets[i], raw, usage.Raw)
		}
	}
	end := r.cursor.log.offset
	mustCheckpoint(t, s.AppendInput(ctx, id, inbox.Input{ID: "next", Kind: inbox.InputExternal, Payload: []byte(`"appended"`)}))
	check() // growth does not change old item locators
	if _, err := s.ReadAnalysisItem(ctx, id, &r.cursor, end); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("read beyond the observed committed prefix: %v", err)
	}
	moved, err := s.ArchiveChild(ctx, ArchiveEntry{ChildID: id, ParentID: "parent", OperationID: "start", Status: operation.StatusCompleted})
	if err != nil || !moved {
		t.Fatal(moved, err)
	}
	check()
	path, err := s.ResolveSessionPath(id)
	mustCheckpoint(t, err)
	encoded, err := os.ReadFile(path)
	mustCheckpoint(t, err)
	mustCheckpoint(t, publishFile(s.directory, path, encoded))
	if _, err := s.ReadAnalysisItem(ctx, id, &r.cursor, r.offsets[0]); err == nil {
		t.Fatal("accepted an offset from a replaced inode before refreshing the cursor")
	}
	mustCheckpoint(t, r.read(ctx, s, id))
	check()
}

// The analysis scan keeps only the raw provider usage members the analysis
// reads. Export reads the canonical item, so ReadAnalysisItem keeps all of it.
func TestReadAnalysisKeepsOnlyReadRawUsageMembers(t *testing.T) {
	ctx := t.Context()
	s, err := New(t.TempDir())
	mustCheckpoint(t, err)
	const id session.ID = "analysis-raw-usage"
	_, err = s.Create(ctx, id)
	mustCheckpoint(t, err)
	cases := []struct{ raw, want string }{
		{`{"input_tokens":5,"attribution":{"items":{"msg_1":{"input_tokens":1,"content":[{"output_tokens":2}]}}},"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":0},"output_tokens":7,"total_tokens":12}`,
			`{"input_tokens":5,"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":0},"output_tokens":7}`},
		{`{"attribution":{"request_fields":{"tools":{"input_tokens":3}}}}`, `{}`},
		{`null`, `null`},
		{`[1,{"input_tokens":2}]`, `[1,{"input_tokens":2}]`},
	}
	var previous session.TurnID
	for i, c := range cases {
		turn := session.TurnID(fmt.Sprintf("turn-%d", i))
		mustCheckpoint(t, s.AppendTurn(ctx, id, session.Turn{ID: turn, PreviousTurnID: previous, Type: session.TurnRegular}))
		mustCheckpoint(t, s.AppendModelResponse(ctx, id, sessionstore.ModelResponse{TurnID: turn, Response: llm.Response{
			Stop: llm.StopComplete, Usage: llm.Usage{InputTokens: 5, OutputTokens: 7, CachedInputTokens: 2, Raw: []byte(c.raw)}}}))
		previous = turn
	}
	var r analysisReplayFixture
	mustCheckpoint(t, r.read(ctx, s, id))
	var seen int
	for i, item := range r.items {
		response, ok := item.Data.(sessionstore.ModelResponse)
		if !ok {
			continue
		}
		c := cases[seen]
		seen++
		u := response.Response.Usage
		if string(u.Raw) != c.want || u.InputTokens != 5 || u.OutputTokens != 7 || u.CachedInputTokens != 2 {
			t.Fatalf("analysis usage %d = %+v, Raw %s; want Raw %s", seen, u, u.Raw, c.want)
		}
		full, err := s.ReadAnalysisItem(ctx, id, &r.cursor, r.offsets[i])
		mustCheckpoint(t, err)
		if raw := full.Data.(sessionstore.ModelResponse).Response.Usage.Raw; string(raw) != c.raw {
			t.Fatalf("export item %d Raw = %s, want the canonical %s", seen, raw, c.raw)
		}
	}
	if seen != len(cases) {
		t.Fatalf("observed %d model responses, want %d", seen, len(cases))
	}
}

// An unchanged record is checked without reading it, including after it is
// archived. Appends made later through the archived path are still observed.
func TestReadAnalysisFollowsAppendsToArchivedRecord(t *testing.T) {
	ctx := t.Context()
	s, err := New(t.TempDir())
	mustCheckpoint(t, err)
	const id session.ID = "analysis-archived-append"
	_, err = s.Create(ctx, id)
	mustCheckpoint(t, err)
	appendInput := func(key string) {
		t.Helper()
		mustCheckpoint(t, s.AppendInput(ctx, id, inbox.Input{ID: inbox.ID(key), Kind: inbox.InputExternal, Payload: []byte(`"` + key + `"`)}))
	}
	appendInput("first")
	var r analysisReplayFixture
	mustCheckpoint(t, r.read(ctx, s, id))
	moved, err := s.ArchiveChild(ctx, ArchiveEntry{ChildID: id, ParentID: "parent", OperationID: "start", Status: operation.StatusCompleted})
	if err != nil || !moved {
		t.Fatal(moved, err)
	}
	for range 2 { // the first read resolves the archive; the second only checks it
		mustCheckpoint(t, r.read(ctx, s, id))
		if len(r.items) != 1 || r.resets != 1 || r.cursor.LastReadBytes() != 0 {
			t.Fatalf("unchanged archived record was read again: items=%d resets=%d bytes=%d", len(r.items), r.resets, r.cursor.LastReadBytes())
		}
	}
	appendInput("second")
	mustCheckpoint(t, r.read(ctx, s, id))
	if len(r.items) != 2 || r.resets != 1 || r.cursor.LastReadBytes() == 0 {
		t.Fatalf("append to the archived record was not observed: items=%d resets=%d", len(r.items), r.resets)
	}
	r.compare(t, s, id, `{"Through":2,"Rows":[{"After":1,"Events":{"recent_event":1,"request":1}},{"After":2,"Events":{"recent_event":1,"request":1}}]}`)
}
