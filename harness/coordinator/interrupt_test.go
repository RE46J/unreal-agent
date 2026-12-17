package coordinator

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func TestRestoredEndedNoticeKeepsRunningAndReadsUserAtBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		peer, _ := json.Marshal(inbox.PeerMessage{Version: 1, Sender: "child", Target: "session-1", Handle: "h", Kind: "ended", Text: "Child h stopped because Unreal Agent restarted."})
		run.store.items = []sessionstore.Item{
			storedItem(1, sessionstore.ItemInput, externalEvent(t, 0, "task", "delegate")),
			storedItem(2, sessionstore.ItemTurn, session.Turn{ID: "original", Type: session.TurnRegular}),
			storedItem(3, sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: "original", Response: textResponse("delegated")}),
			storedItem(4, sessionstore.ItemInput, inbox.Input{ID: "restarted:h", Kind: inbox.InputPeer, Payload: peer}),
		}
		run.start(t)
		if len(run.calls) != 1 || !strings.Contains(requestDump(t, run.calls[0].request), "Child h stopped") {
			t.Fatal("restored ended message did not wake a background turn")
		}
		options := run.current.dependencies.LLM.(*fakeAdapter).requestOptionsSnapshot()[0]
		if err := options.BeginTools(run.calls[0].ctx, false); err != nil {
			t.Fatal(err)
		}
		run.input(t, externalEvent(t, 1, "user", "answer me first"))
		assertBatchInputOnce(t, run, options, "answer me first")
	})
}

// /stop sub cancels only child agents and /stop main only the agent's own
// operations.
func TestStopMainAndSubCancelSeparateOperations(t *testing.T) {
	store := emptyFakeStore()
	manager := newFakeOperationManager()
	c := newTestCoordinator(store, newTestInbox(t), manager, contextbuilder.NewBuilder(), tool.NewRegistry(tool.StaticTranslators{}))
	for id, plan := range map[operation.ID]string{"child": "subagent", "own": "native_file"} {
		spec, err := operation.NewRemoteJobSpec(operation.RemoteJobPlan{Type: operation.RemoteJobPlanType(plan), Version: 1, Data: jsontext.Value("{}")})
		if err != nil {
			t.Fatal(err)
		}
		c.state.operations[id] = operation.Operation{ID: id, Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength, Status: operation.StatusAwaiting}
	}
	control := func(mode inbox.ControlMode) {
		data, _ := json.Marshal(inbox.ControlMessage{Mode: mode, Reason: "terminal user requested stop"})
		if err := c.handleInboxInput(t.Context(), inbox.Input{ID: inbox.ID(mode), Kind: inbox.InputControl, Payload: data}); err != nil {
			t.Fatal(err)
		}
	}
	control(inbox.CancelChildren)
	if !slices.Equal(manager.cancels, []operation.ID{"child"}) {
		t.Fatalf("/stop sub canceled %v, want the child only", manager.cancels)
	}
	control(inbox.InterruptAgent)
	if !slices.Equal(manager.cancels, []operation.ID{"child", "own"}) {
		t.Fatalf("/stop main canceled %v, want the agent's own operation", manager.cancels)
	}
	if !c.held() {
		t.Fatal("/stop main did not hold the model for the user")
	}
}

func TestChildWaitReadsUserAtBatch(t *testing.T) {
	for _, when := range []string{"before bridge", "before wait", "during wait"} {
		t.Run(when, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				run := newStopTestRun(t, 0)
				run.start(t)
				run.input(t, externalEvent(t, 0, "task", "delegate"))
				opt := run.current.dependencies.LLM.(*fakeAdapter).requestOptionsSnapshot()[0]
				begin := func(waiting bool) {
					t.Helper()
					if err := opt.BeginTools(run.calls[0].ctx, waiting); err != nil {
						t.Fatal("tool rendezvous failed", err)
					}
				}
				if when != "before bridge" {
					begin(false)
				}
				if when == "during wait" {
					begin(true)
				}
				run.input(t, externalEvent(t, 1, "queued", "answer first"))
				if when == "before bridge" {
					begin(false)
				}
				if when != "during wait" {
					begin(true)
				}
				assertBatchInputOnce(t, run, opt, "answer first")
			})
		})
	}
}

func assertBatchInputOnce(t *testing.T, run *stopTestRun, opt llm.RequestOptions, text string) {
	t.Helper()
	call := run.calls[0]
	if call.ctx.Err() != nil || len(run.calls) != 1 || len(run.operations.cancels) != 0 {
		t.Fatal("user input interrupted the active tool batch")
	}
	if got := run.store.appendedInputs; len(got) == 0 || !got[len(got)-1].Deferred || got[len(got)-1].Kind != inbox.InputExternal {
		t.Fatalf("user input not queued immediately: %+v", got)
	}
	inputs, err := opt.Steering(call.ctx)
	if err != nil || !slices.Equal(inputs, []llm.BatchInput{{Text: text}}) {
		t.Fatalf("batch inputs = %+v, err=%v", inputs, err)
	}
	if again, err := opt.Steering(call.ctx); err != nil || len(again) != 0 {
		t.Fatalf("input repeated: %+v, err=%v", again, err)
	}
	run.respond(t, 0, textResponse("answered"))
	if len(run.calls) != 1 || run.current.pendingInputs() != 0 || len(run.store.appendedResponses) != 1 {
		t.Fatal("batch did not finish in the original call")
	}
}

func TestSteeredInputDoesNotInterruptALaterChildWaitOrStartAnotherTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		run.start(t)
		run.input(t, externalEvent(t, 0, "task", "work"))
		opt := run.current.dependencies.LLM.(*fakeAdapter).requestOptionsSnapshot()[0]
		if err := opt.BeginTools(run.calls[0].ctx, false); err != nil {
			t.Fatal(err)
		}
		run.input(t, externalEvent(t, 1, "queued", "answer now"))
		inputs, err := opt.Steering(run.calls[0].ctx)
		if err != nil || !slices.Equal(inputs, []llm.BatchInput{{Text: "answer now"}}) {
			t.Fatal("steering", inputs, err)
		}
		if err := opt.BeginTools(run.calls[0].ctx, true); err != nil || run.calls[0].ctx.Err() != nil {
			t.Fatal("already delivered input interrupted a later wait", err)
		}
		run.respond(t, 0, textResponse("answered"))
		if len(run.calls) != 1 || run.current.pendingInputs() != 0 {
			t.Fatal("steered input was resent")
		}
	})
}

func TestCompletedChildWaitKeepsForegroundWorkRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		run.start(t)
		run.input(t, externalEvent(t, 0, "task", "work"))
		options := run.current.dependencies.LLM.(*fakeAdapter).requestOptionsSnapshot()[0]
		for _, waiting := range []bool{true, false} {
			if err := options.BeginTools(run.calls[0].ctx, waiting); err != nil {
				t.Fatal(err)
			}
		}
		run.input(t, externalEvent(t, 1, "queued", "follow-up"))
		if run.calls[0].ctx.Err() != nil || len(run.calls) != 1 {
			t.Fatal("a completed wait made later foreground work interruptible")
		}
		run.respond(t, 0, llm.Response{})
		run.respond(t, 1, textResponse("Done."))
	})
}

// /stop main ends the model call and the agent's tools, and the model waits
// for the user's next input, which carries what happened meanwhile.
func TestStopMainWaitsForTheUser(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 1)
		run.start(t)
		run.input(t, externalEvent(t, 1, "work", "check progress"))
		run.input(t, stopInput(t, "interrupt", inbox.InterruptAgent))
		if run.calls[0].ctx.Err() == nil {
			t.Fatal("/stop main did not interrupt the model call")
		}
		if len(run.operations.cancels) != 1 {
			t.Fatalf("cancellations = %v, want the running tool", run.operations.cancels)
		}
		run.update(t, 0, operation.StatusCanceled)
		run.assertRunning(t)
		if len(run.calls) != 1 {
			t.Fatal("the canceled tool called the model before the user spoke")
		}
		run.input(t, externalEvent(t, 2, "next", "do something else"))
		if len(run.calls) != 2 {
			t.Fatalf("requests = %d, want the user's next input to call the model", len(run.calls))
		}
		assertStopResult(t, run.calls[1].request, "call-0", string(operation.StatusCanceled))
		if !strings.Contains(requestDump(t, run.calls[1].request), "do something else") {
			t.Fatal("the next request lacks the user's input")
		}
		run.respond(t, 1, textResponse("Done."))
		run.assertRunning(t)
	})
}

func requestDump(t *testing.T, request any) string {
	t.Helper()
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A child can commit its parent's hard stop before the process is reaped.
// Its next assignment comes from the parent, never from a human input.
func TestStoppedChildContinuation(t *testing.T) {
	child := identity.ChildID("parent", "job")
	peer := func(id inbox.ID, target session.ID, handle, kind string, rework uint64, text string) inbox.Input {
		t.Helper()
		raw, err := json.Marshal(inbox.PeerMessage{
			Version: 1, Sender: "parent", Target: string(target), Handle: handle,
			Kind: kind, Rework: rework, Text: text,
		})
		if err != nil {
			t.Fatal(err)
		}
		return inbox.Input{ID: id, Kind: inbox.InputPeer, Payload: raw}
	}
	next := peer("continue:next", child, "job", "message", 1, "revise this")
	for _, tc := range []struct {
		name                      string
		input                     inbox.Input
		stale, replay, stop, wake bool
	}{
		{name: "initial", input: next, wake: true},
		{name: "replayed", input: next, replay: true, wake: true},
		{name: "ordinary", input: peer("send", child, "job", "message", 0, "note")},
		{name: "ended", input: peer("notice", child, "job", "ended", 1, "ended")},
		{name: "wrong handle", input: peer("continue:next", child, "other", "message", 1, "revise")},
		{name: "wrong session", input: peer("continue:next", "other", "job", "message", 1, "revise")},
		{name: "stale attempt", input: next, stale: true},
		{name: "new stop", input: next, stop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				run := newStopTestRun(t, 0)
				run.current.dependencies.SessionID = child
				original := peer("task:job", child, "job", "message", 0, "original task")
				if tc.stale {
					original = peer("continue:first", child, "job", "message", 1, "previous assignment")
				}
				run.store.items = []sessionstore.Item{
					storedItem(1, sessionstore.ItemInput, original),
					storedItem(2, sessionstore.ItemTurn, session.Turn{ID: "original", Type: session.TurnRegular}),
					storedItem(3, sessionstore.ItemInput, stopInput(t, "stop:job", inbox.StopHard)),
				}
				if tc.replay {
					run.store.items = append(run.store.items, storedItem(4, sessionstore.ItemInput, tc.input))
				} else {
					run.current.dependencies.InitialInputs = []inbox.Input{tc.input}
				}
				if tc.stop {
					submitTestInput(t, run.inputs, stopInput(t, "stop:again", inbox.StopHard))
					synctest.Wait()
				}
				run.start(t)
				if tc.wake {
					if len(run.calls) != 1 || !strings.Contains(requestDump(t, run.calls[0].request), "revise this") {
						t.Fatal("child did not start the requested continuation")
					}
					run.respond(t, 0, textResponse("Done."))
					if len(run.calls) != 1 {
						t.Fatal("child repeated the continuation")
					}
				} else if len(run.calls) != 0 || !run.current.held() {
					t.Fatal("input bypassed the stop")
				}
				if !tc.stop {
					run.input(t, stopInput(t, "close", inbox.StopHard))
				}
				run.assertStopped(t)
			})
		})
	}
}
