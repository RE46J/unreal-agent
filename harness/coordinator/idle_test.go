package coordinator

import (
	"encoding/json/v2"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
)

// Maintenance now runs on the keep-alive clock, so these tests shorten its
// delay and keep a child running: that is when the clock is armed.
func TestIdleMaintenanceYieldsToUserAndPeerTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		adapter := &keepAliveTestAdapter{Adapter: run.current.dependencies.LLM, end: make(chan struct{})}
		run.current.dependencies.LLM = adapter
		run.current.dependencies.KeepAliveAfter = 50 * time.Millisecond
		run.current.dependencies.KeepAliveLatest = time.Hour
		run.start(t)
		startChildOperation(t, run, "child-op")
		run.input(t, externalEvent(t, 0, "first", "first task"))
		if adapter.idleCount() != 0 {
			t.Fatal("maintenance ran during Respond")
		}
		run.respond(t, 0, textResponse("first done"))
		if adapter.idleCount() != 0 {
			t.Fatal("maintenance ran before the keep-alive delay")
		}
		synctest.Sleep(60 * time.Millisecond)
		synctest.Wait()
		if adapter.idleCount() != 1 || idleContexts(adapter, 0).Err() != nil {
			t.Fatal("no idle maintenance at the keep-alive delay")
		}
		run.input(t, settingsInput(t, "effort", inbox.Settings{ReasoningEffort: llm.ReasoningEffortHigh}))
		if adapter.idleCount() != 1 || idleContexts(adapter, 0).Err() != nil || len(run.calls) != 1 {
			t.Fatal("settings interrupted maintenance or started a model turn")
		}
		run.input(t, progressPeerInput(t, "progress", "progress", "tests still running"))
		if adapter.idleCount() != 1 || idleContexts(adapter, 0).Err() != nil || len(run.calls) != 1 {
			t.Fatal("child progress interrupted maintenance or started a model turn")
		}
		run.input(t, externalEvent(t, 1, "second", "second task"))
		if len(run.calls) != 2 || idleContexts(adapter, 0).Err() == nil {
			t.Fatal("new user turn did not cancel and join maintenance")
		}
		run.respond(t, 1, textResponse("second done"))
		synctest.Sleep(60 * time.Millisecond)
		synctest.Wait()
		if adapter.idleCount() != 2 {
			t.Fatal("maintenance did not restart at the next keep-alive delay")
		}
		payload, err := json.Marshal(inbox.PeerMessage{Version: 1, Sender: "child", Target: "session-1", Handle: "h", Kind: "ended", Text: "Child h ended; review the result."})
		if err != nil {
			t.Fatal(err)
		}
		run.input(t, inbox.Input{ID: "child-ended", Kind: inbox.InputPeer, Payload: payload}, progressPeerInput(t, "message", "message", "child result"))
		if len(run.calls) != 3 || idleContexts(adapter, 1).Err() == nil || run.current.state.turnPeerInputs != 2 || run.current.turnExternals != 2 {
			t.Fatal("peer reports did not immediately interrupt maintenance and deliver queued inputs")
		}
		if run.current.state.currentTurnInputs != run.current.state.availableInputs {
			t.Fatal("queued child inputs were not included in the turn")
		}
		run.respond(t, 2, textResponse("reviewed"))
		synctest.Sleep(60 * time.Millisecond)
		synctest.Wait()
		if adapter.idleCount() != 3 {
			t.Fatal("maintenance did not restart after the child turn")
		}
		finishChildOperation(t, run, "child-op")
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
		if idleContexts(adapter, 2).Err() == nil {
			t.Fatal("Session stop left maintenance running")
		}
	})
}

// A tool of the parent's own keeps the clock off: maintenance waits for it.
func TestIdleMaintenanceWaitsForTools(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 1)
		adapter := &keepAliveTestAdapter{Adapter: run.current.dependencies.LLM, end: make(chan struct{})}
		run.current.dependencies.LLM = adapter
		run.current.dependencies.KeepAliveAfter = 50 * time.Millisecond
		run.current.dependencies.KeepAliveLatest = time.Hour
		run.start(t)
		startChildOperation(t, run, "child-op")
		if adapter.idleCount() != 0 {
			t.Fatal("maintenance ran with a pending operation")
		}
		run.input(t, externalEvent(t, 0, "task", "wait for the tool"))
		run.respond(t, 0, textResponse("waiting for the tool"))
		synctest.Sleep(60 * time.Millisecond)
		synctest.Wait()
		if adapter.idleCount() != 0 {
			t.Fatal("maintenance ran while the parent's own tool was unfinished")
		}
		run.update(t, 0, operation.StatusCompleted)
		if len(run.calls) != 2 || adapter.idleCount() != 0 {
			t.Fatal("tool result must reach the model before maintenance")
		}
		run.respond(t, 1, textResponse("finished tools"))
		synctest.Sleep(60 * time.Millisecond)
		synctest.Wait()
		if adapter.idleCount() != 1 {
			t.Fatal("maintenance did not start after tools and model finished")
		}
		finishChildOperation(t, run, "child-op")
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
	})
}
