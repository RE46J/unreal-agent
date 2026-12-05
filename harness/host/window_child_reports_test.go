package host

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func TestHostWindowRetainsChildReportRows(t *testing.T) {
	for _, count := range []int{9, 360} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			store, err := localfile.New(dir)
			checkHostRestore(t, err)
			const id session.ID = "report-parent"
			_, err = store.Create(ctx, id)
			checkHostRestore(t, err)
			checkHostRestore(t, store.AppendInput(ctx, id, input("old", "Review the previous child reports.")))
			want := make(map[string]contextstate.ChildSummary, count)
			for i := range count {
				handle := fmt.Sprintf("worker-%03d", i)
				title := fmt.Sprintf("Verify work item %03d", i)
				loc := seedWindowChildReport(t, store, id, handle, title)
				want[handle] = contextstate.ChildSummary{Title: title, State: contextstate.ChildFinished, Accept: contextstate.AcceptPending, Report: loc}
			}
			checkHostRestore(t, store.AppendTurn(ctx, id, session.Turn{ID: "review", Type: session.TurnRegular}))
			checkHostRestore(t, store.AppendModelResponse(ctx, id, sessionstore.ModelResponse{
				TurnID: "review", Response: llm.Response{Stop: llm.StopComplete, Output: []llm.Item{{Type: llm.ItemMessage,
					Data: llm.Message{Role: llm.RoleAssistant, Text: strings.Repeat("previous work\n", 8_000)},
				}}},
			}))

			requests := make(chan llm.Request, 1)
			h, err := New(ctx, Config{Directory: dir, Build: func(ctx context.Context, _ session.ID) (Runtime, error) {
				registry := tool.NewRegistry(tool.StaticTranslators{})
				b, engine, err := windowBuilder(registry, contextengine.Config{WindowThresholdTokens: 20_000})
				return Runtime{Builder: b, ContextEngine: engine, Tools: registry, Operations: operation.NewLocalOperationManager(ctx),
					LLM: modelFunc(func(_ context.Context, req llm.Request, _ llm.RequestOptions) (llm.Response, error) {
						requests <- req
						return llm.Response{Stop: llm.StopComplete}, nil
					})}, err
			}})
			checkHostRestore(t, err)
			t.Cleanup(func() { h.Close() })
			s, err := h.Resume(ctx, Options{ID: id})
			checkHostRestore(t, err)
			var firstReview record.Locator
			for i := range count {
				handle := fmt.Sprintf("worker-%03d", i)
				row := want[handle]
				var action contextstate.Action
				switch i % 3 {
				case 0:
					action, row.Accept = contextstate.Accept, contextstate.AcceptAccepted
				case 1:
					action, row.Accept = contextstate.Reject, contextstate.AcceptRejected
				default:
					continue
				}
				row.ReviewReason = fmt.Sprintf("Review of item %03d: %s\nChecked the evidence.", i, row.Accept)
				args, err := json.Marshal(contextstate.ReviewNote{Handle: handle, Why: row.ReviewReason})
				checkHostRestore(t, err)
				result, err := s.ContextCommand(ctx, s.Generation, handle, contextstate.Command{Action: action, Args: args})
				checkHostRestore(t, err)
				row.LastEvent = result.Locator
				want[handle] = row
				if i == 0 {
					firstReview = result.Locator
				}
			}
			_, err = s.Submit(timeout(t), s.Generation, input("current", "Continue the review with the recorded findings."))
			checkHostRestore(t, err)
			var request llm.Request
			select {
			case request = <-requests:
			case <-s.Done():
				t.Fatalf("Host stopped before rebuilding the window: %v", s.Wait(ctx))
			case <-timeout(t).Done():
				t.Fatal("no model request after the rebuild")
			}
			if !request.PublicHistory || len(request.Input) < 2 {
				t.Fatal("missing rebuilt model context")
			}
			heading, body, _ := strings.Cut(contextengine.Text(request.Input[1]), "\n")
			var state contextstate.State
			checkHostRestore(t, json.Unmarshal([]byte(body), &state))
			checkRow := func(handle string, title string, status contextstate.ChildStatus, review contextstate.Acceptance, reason string, report, event record.Locator) {
				t.Helper()
				w, ok := want[handle]
				if !ok || title != w.Title || status != w.State || review != w.Accept || reason != w.ReviewReason || report != w.Report ||
					w.LastEvent != "" && event != w.LastEvent {
					t.Fatalf("child %s: title=%q state=%q review=%q reason=%q report=%q event=%q; want %+v", handle, title, status, review, reason, report, event, w)
				}
			}
			shown := len(state.Children.Current)
			if state.Children.Processed.Count != uint64(count) || len(state.Children.Settled) != 0 || strings.Contains(body, "brief body sentinel") || strings.Contains(body, "report body sentinel") {
				t.Fatalf("wrong child projection: processed=%d shown=%d settled=%d", state.Children.Processed.Count, shown, len(state.Children.Settled))
			}
			for handle, c := range state.Children.Current {
				checkRow(handle, c.Title, c.State, c.Accept, c.ReviewReason, c.Report, c.LastEvent)
			}
			const stateIndex = record.Locator("rec:report-parent/context/state")
			if count == 9 {
				if shown != count {
					t.Fatalf("only %d of %d finished children fit in the rebuilt state", shown, count)
				}
				for _, handle := range []string{"worker-000", "worker-001", "worker-002"} {
					address, err := state.Children.Current[handle].Report.Address()
					checkHostRestore(t, err)
					address.Section = "summary"
					page, err := s.RecordShow(ctx, address.Locator(), 0)
					checkHostRestore(t, err)
					if string(page.Bytes) != "report body sentinel: "+handle {
						t.Fatalf("canonical report for %s: %q", handle, page.Bytes)
					}
				}
			} else {
				if shown == 0 || shown >= count || !strings.Contains(heading, string(stateIndex)) {
					t.Fatalf("budget did not keep a bounded set of rows plus the state index: %d/%d; heading=%q", shown, count, heading)
				}
				page, err := s.RecordShow(ctx, stateIndex, 0)
				checkHostRestore(t, err)
				var full contextstate.State
				checkHostRestore(t, json.Unmarshal(page.Bytes, &full))
				if got := len(full.Children.Settled) + len(full.Children.Current); got != count {
					t.Fatalf("state index returned %d/%d rows", got, count)
				}
				for handle, row := range full.Children.Settled {
					checkRow(handle, row.Title, row.State, row.Accept, row.ReviewReason, row.Report, row.LastEvent)
				}
				for handle, child := range full.Children.Current {
					checkRow(handle, child.Title, child.State, child.Accept, child.ReviewReason, child.Report, child.LastEvent)
				}
				t.Logf("L3 %s: %d child rows (%d outside L2)", stateIndex, count, count-shown)
			}
			stop(t, s)
			_, items, _, err := store.ReadSnapshot(ctx, id)
			checkHostRestore(t, err)
			for _, item := range items {
				if r, ok := item.Data.(sessionstore.HostRecord); ok && r.Context != nil && r.Context.Kind == sessionstore.ContextWindowBoundary && r.Context.Text == contextengine.Text(request.Input[1]) {
					w := r.Context.Window
					if w.L2TargetTokens != 5_000 || w.L2Tokens <= 0 || w.L2Tokens > w.L2TargetTokens || w.AfterTokens > w.RebuildTargetTokens {
						t.Fatalf("existing rebuild targets not met: %+v", w)
					}
					t.Logf("children=%d (accepted=%d rejected=%d pending=%d), L2 rows=%d, L2 bytes=%d, L2=%d/%d tokens, rebuild=%d/%d tokens, boundary=%s, review=%s, finish=%s", count, count/3, count/3, count/3, shown, len(body), w.L2Tokens, w.L2TargetTokens, w.AfterTokens, w.RebuildTargetTokens, record.Item(string(id), uint64(item.Sequence)), firstReview, want["worker-000"].Report)
					return
				}
			}
			t.Fatal("model-visible state has no canonical window boundary")
		})
	}
}

func seedWindowChildReport(t *testing.T, store *localfile.Store, parent session.ID, handle, title string) record.Locator {
	t.Helper()
	ctx := t.Context()
	marshal := func(v any) []byte {
		t.Helper()
		b, err := json.Marshal(v)
		checkHostRestore(t, err)
		return b
	}
	id := identity.ChildID(parent, operation.ID(handle))
	plan := marshal(struct {
		archivePlan
		Brief map[string]string
	}{archivePlan{Version: 1, Action: "start", ParentID: parent, ChildID: id}, map[string]string{"title": title, "purpose": "brief body sentinel"}})
	spec, err := operation.NewRemoteJobSpec(operation.RemoteJobPlan{Type: "subagent", Version: 1, Data: plan})
	checkHostRestore(t, err)
	intent := inbox.Input{ID: inbox.ID("start:" + handle), Kind: inbox.InputControl, Payload: marshal(inbox.ControlMessage{
		Mode: inbox.DispatchOperation, Parameters: inbox.OperationIntent{OperationID: handle, ToolName: "SubagentStart", Spec: marshal(spec)},
	})}
	checkHostRestore(t, store.AppendInput(ctx, parent, intent))
	op, err := sessionstore.DecodeOperationIntent(intent)
	checkHostRestore(t, err)
	job, err := operation.DecodeRemoteJobState(op)
	checkHostRestore(t, err)
	finish := &sessionstore.FinishRecord{Version: 1, OperationID: "finish", Result: sessionstore.FinishResult{
		Status: "completed", Summary: "report body sentinel: " + handle,
	}}
	_, err = store.Create(ctx, id)
	checkHostRestore(t, err)
	item, err := store.AppendHostRecordRecorded(ctx, id, sessionstore.HostRecord{Version: 1, Kind: "finish", Finish: finish})
	checkHostRestore(t, err)
	report := record.Address{Session: string(id), Sequence: uint64(item.Sequence), Kind: record.ChildReport, Handle: handle}.Locator()
	job.Handle = marshal(struct {
		Version       uint32
		Finish        *sessionstore.FinishRecord
		FinishLocator record.Locator
	}{1, finish, report})
	step, err := operation.UpdateRemoteJob(op, job, operation.StatusCompleted)
	checkHostRestore(t, err)
	checkHostRestore(t, store.SaveOperation(ctx, parent, *step.Operation))
	peer := inbox.PeerMessage{Version: 1, Sender: string(id), Target: string(parent), Handle: handle, Kind: "ended", ReportIncluded: true, ReportLocator: report, Text: "Child report delivered."}
	checkHostRestore(t, store.AppendInput(ctx, parent, inbox.Input{ID: inbox.ID("ended:" + handle), Kind: inbox.InputPeer, Payload: marshal(peer)}))
	return report
}
