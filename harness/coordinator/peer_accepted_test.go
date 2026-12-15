package coordinator

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
)

func acceptedPeerInput(t *testing.T, id inbox.ID, text string) inbox.Input {
	t.Helper()
	payload, err := json.Marshal(inbox.PeerMessage{Version: 1, Sender: "child", Target: "session-1", Handle: "child-op", Kind: "ended", AutoAccepted: true, Text: text})
	if err != nil {
		t.Fatal(err)
	}
	return inbox.Input{ID: id, Kind: inbox.InputPeer, Payload: payload}
}

// A child whose work the harness checked and accepted does not wake the
// parent. The notice rides along with the parent's next request, which the
// user's own input or an ordinary notice of another child still starts.
func TestAcceptedChildNoticeWaitsForTheNextParentTurn(t *testing.T) {
	for _, wake := range []string{"user", "ended"} {
		t.Run(wake, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				run := newStopTestRun(t, 0)
				run.start(t)
				run.input(t, externalEvent(t, 0, "task", "delegate work"))
				run.respond(t, 0, textResponse("delegated"))
				run.input(t, acceptedPeerInput(t, "accepted", "Child child-op passed the machine check and the harness accepted it"))
				if run.modelCallCount() != 1 || run.current.wakingInputs() != 0 {
					t.Fatalf("an accepted notice woke the parent: calls=%d waking=%d", run.modelCallCount(), run.current.wakingInputs())
				}
				if len(run.store.appendedInputs) != 2 {
					t.Fatalf("accepted notice was not recorded: %v", run.store.appendedInputs)
				}
				if peer, err := run.store.appendedInputs[1].DecodePeerMessage(); err != nil || !peer.AutoAccepted || peer.Kind != "ended" {
					t.Fatalf("recorded notice lost its kind: %+v (%v)", peer, err)
				}
				if wake == "user" {
					run.input(t, externalEvent(t, 1, "wake", "review the work"))
				} else {
					run.input(t, progressPeerInput(t, "wake", "ended", "another child needs review"))
				}
				if run.modelCallCount() != 2 {
					t.Fatalf("%s started %d calls, want 2", wake, run.modelCallCount())
				}
				request := requestDump(t, run.calls[1].request)
				if strings.Count(request, "passed the machine check and the harness accepted it") != 1 {
					t.Fatalf("next turn must carry the accepted notice once: %s", request)
				}
				run.respond(t, 1, textResponse("reviewed"))
				if run.modelCallCount() != 2 || run.current.pendingInputs() != 0 {
					t.Fatal("the accepted notice was not consumed with the waking input")
				}
				run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
				run.assertStopped(t)
			})
		})
	}
}

// An ordinary ended notice keeps waking the parent as before.
func TestOrdinaryChildNoticeStillWakesTheParent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		run.start(t)
		run.input(t, externalEvent(t, 0, "task", "delegate work"))
		run.respond(t, 0, textResponse("delegated"))
		run.input(t, progressPeerInput(t, "ended", "ended", "Child child-op ended: completed"))
		if run.modelCallCount() != 2 {
			t.Fatalf("an ordinary ended notice started %d calls, want 2", run.modelCallCount())
		}
		run.respond(t, 1, textResponse("reviewed"))
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
	})
}

// The tool bridge counts the notice in the same way: an accepted notice waits
// for the next request, and the next request carries it exactly once.
func TestAcceptedChildNoticeWaitsForTheToolBridgeBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newToolGraceTestRun(t)
		run.start(t)
		run.input(t, externalEvent(t, 0, "task", "run the tools"))
		run.respond(t, 0, toolGraceResponse("A", "B"))
		updateToolGraceCall(t, run, "A", operation.StatusCompleted)
		run.input(t, acceptedPeerInput(t, "accepted", "Child child-op passed the machine check and the harness accepted it"))
		synctest.Wait()
		if run.requestCount() != 1 {
			t.Fatalf("accepted notice started %d requests before its boundary, want 1", run.requestCount())
		}
		synctest.Sleep(toolCallRunGracePeriod)
		synctest.Wait()
		if run.requestCount() != 2 {
			t.Fatalf("the running tool's receipt started %d requests, want 2", run.requestCount())
		}
		request := requestDump(t, run.calls[1].request)
		if strings.Count(request, "passed the machine check and the harness accepted it") != 1 {
			t.Fatalf("the tool boundary lost or repeated the accepted notice: %s", request)
		}
		run.respond(t, 1, textResponse("waiting"))
		updateToolGraceCall(t, run, "B", operation.StatusCompleted)
		if run.requestCount() != 3 {
			t.Fatalf("requests after the last result = %d, want 3", run.requestCount())
		}
		if strings.Count(requestDump(t, run.calls[2].request), "passed the machine check and the harness accepted it") != 1 {
			t.Fatalf("the notice was repeated after its boundary: %s", requestDump(t, run.calls[2].request))
		}
		run.respond(t, 2, textResponse("done"))
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
	})
}
