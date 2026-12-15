package coordinator

import (
	"context"
	"encoding/json/v2"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
)

// keepAliveTestAdapter records what the cache keep-alive was asked to send.
// Idle runs on the Coordinator's maintenance goroutine, so every log is locked.
type keepAliveTestAdapter struct {
	llm.Adapter
	mutex    sync.Mutex
	requests []llm.Request
	idles    []llm.Request
	options  []llm.RequestOptions
	contexts []context.Context
	// end keeps a maintenance call in flight until the test closes it.
	end chan struct{}
}

func (a *keepAliveTestAdapter) Respond(ctx context.Context, request llm.Request, options llm.RequestOptions) (llm.Response, error) {
	a.mutex.Lock()
	a.requests = append(a.requests, request)
	a.options = append(a.options, options)
	a.mutex.Unlock()
	return a.Adapter.Respond(ctx, request, options)
}

func (a *keepAliveTestAdapter) Idle(ctx context.Context, request llm.Request, options llm.RequestOptions) {
	a.mutex.Lock()
	a.idles = append(a.idles, request)
	a.options = append(a.options, options)
	a.contexts = append(a.contexts, ctx)
	a.mutex.Unlock()
	if a.end == nil {
		return
	}
	select {
	case <-ctx.Done():
	case <-a.end:
	}
}

func (a *keepAliveTestAdapter) idleSnapshot() ([]llm.Request, []llm.RequestOptions, []context.Context) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return append([]llm.Request(nil), a.idles...), append([]llm.RequestOptions(nil), a.options...), append([]context.Context(nil), a.contexts...)
}

func (a *keepAliveTestAdapter) idleCount() int {
	idles, _, _ := a.idleSnapshot()
	return len(idles)
}

func (a *keepAliveTestAdapter) requestSnapshot() []llm.Request {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return append([]llm.Request(nil), a.requests...)
}

// testClock stands in for the wall clock the keep-alive clock reads.
type testClock struct {
	mutex  sync.Mutex
	base   time.Time
	offset time.Duration
}

func (clock *testClock) now() time.Time {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	return clock.base.Add(clock.offset)
}

func (clock *testClock) set(offset time.Duration) {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	clock.offset = offset
}

// idleContexts reads one maintenance call's context under the adapter's lock.
func idleContexts(adapter *keepAliveTestAdapter, index int) context.Context {
	_, _, contexts := adapter.idleSnapshot()
	return contexts[index]
}

// startChildOperation puts one running child in the Coordinator's state, the
// way the parent's SubagentStart call would.
func startChildOperation(t *testing.T, run *stopTestRun, id inbox.ID) {
	t.Helper()
	spec, err := operation.NewRemoteJobSpec(operation.RemoteJobPlan{Type: "subagent", Version: 1, Data: []byte(`{"Action":"start"}`)})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(inbox.ControlMessage{Mode: inbox.DispatchOperation, Parameters: inbox.OperationIntent{OperationID: string(id), ToolName: "SubagentStart", Spec: raw}})
	if err != nil {
		t.Fatal(err)
	}
	run.input(t, inbox.Input{ID: inbox.ID("start:" + string(id)), Kind: inbox.InputControl, Payload: payload})
	op, ok := run.current.state.operations[operation.ID(id)]
	if !ok || operationIsTerminal(op.Status) || !isChildStart(op) {
		t.Fatalf("child %q is not a running start: %+v", id, op)
	}
}

// finishChildOperation ends a running child so a when-idle stop can complete.
func finishChildOperation(t *testing.T, run *stopTestRun, id operation.ID) {
	t.Helper()
	op := run.current.state.operations[id]
	op.Status = operation.StatusCompleted
	run.operations.updates <- op
	synctest.Wait()
	synctest.Sleep(2 * slurpIdleTimeout)
	synctest.Wait()
	if run.current.hasPendingOperations() {
		t.Fatalf("child %q stayed running", id)
	}
}

// A parent waiting on a child rings its clock at the keep-alive delay, sends
// the last real request again, and keeps counting from that call's end.
func TestKeepAliveClockRepeatsTheLastRealRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		adapter := &keepAliveTestAdapter{Adapter: run.current.dependencies.LLM}
		run.current.dependencies.LLM = adapter
		run.current.dependencies.KeepAliveAfter = 50 * time.Millisecond
		run.current.dependencies.KeepAliveLatest = 2 * time.Second
		run.start(t)
		run.input(t, externalEvent(t, 0, "task", "delegate the work"))
		startChildOperation(t, run, "child-op")
		run.respond(t, 0, textResponse("delegated"))
		if adapter.idleCount() != 0 {
			t.Fatal("maintenance ran before the keep-alive delay")
		}
		synctest.Sleep(60 * time.Millisecond)
		synctest.Wait()
		idles, _, _ := adapter.idleSnapshot()
		if len(idles) != 1 {
			t.Fatalf("keep-alive calls after the delay = %d, want 1", len(idles))
		}
		if len(run.calls) != 1 {
			t.Fatalf("keep-alive started a model turn: calls=%d", len(run.calls))
		}
		if len(adapter.requestSnapshot()) != 1 || !reflect.DeepEqual(idles[0], run.calls[0].request) {
			t.Fatal("keep-alive did not repeat the last real request")
		}
		synctest.Sleep(60 * time.Millisecond)
		synctest.Wait()
		if adapter.idleCount() != 2 {
			t.Fatalf("keep-alive calls at the next delay = %d, want 2", adapter.idleCount())
		}
		if !reflect.DeepEqual(run.current.idleRequest, run.calls[0].request) {
			t.Fatal("the keep-alive consumed the retained request")
		}
		finishChildOperation(t, run, "child-op")
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
	})
}

// Without a working child or an accepted notice the parent keeps no clock at
// all: becoming idle no longer starts maintenance by itself.
func TestKeepAliveClockRunsOnlyWithAChildOrAcceptedNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		adapter := &keepAliveTestAdapter{Adapter: run.current.dependencies.LLM}
		run.current.dependencies.LLM = adapter
		run.current.dependencies.KeepAliveAfter = 20 * time.Millisecond
		run.current.dependencies.KeepAliveLatest = time.Second
		run.start(t)
		run.input(t, externalEvent(t, 0, "task", "work alone"))
		run.respond(t, 0, textResponse("done"))
		synctest.Sleep(200 * time.Millisecond)
		synctest.Wait()
		if adapter.idleCount() != 0 || len(run.calls) != 1 {
			t.Fatalf("an idle parent without work started maintenance: idles=%d calls=%d", adapter.idleCount(), len(run.calls))
		}
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
	})
}

// On WSL a 280-second sleep took about 307 wall seconds. Waiting 55
// monotonic minutes in one shot missed even the 58-minute cutoff.
func TestKeepAliveTracksWallTimeWhileTheParentGetsNoEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		adapter := &keepAliveTestAdapter{Adapter: run.current.dependencies.LLM}
		run.current.dependencies.LLM = adapter
		start := time.Now()
		run.current.dependencies.Now = func() time.Time {
			return start.Add(time.Since(start) * 307 / 280)
		}
		run.start(t)
		run.input(t, externalEvent(t, 0, "task", "delegate the work"))
		startChildOperation(t, run, "child-op")
		run.input(t, progressPeerInput(t, "child-ready", "ready", "ready"))
		run.respond(t, 0, textResponse("delegated"))
		synctest.Sleep(50 * time.Minute) // 54m49s on the wall clock
		synctest.Wait()
		if adapter.idleCount() != 0 {
			t.Fatal("maintenance ran before 55 wall minutes")
		}
		synctest.Sleep(time.Minute) // 55m55s on the wall clock
		synctest.Wait()
		if adapter.idleCount() != 1 || run.modelCallCount() != 1 {
			t.Fatalf("want one maintenance call, no extra turn: idles=%d calls=%d", adapter.idleCount(), run.modelCallCount())
		}
		finishChildOperation(t, run, "child-op")
		synctest.Sleep(time.Hour)
		synctest.Wait()
		if adapter.idleCount() != 1 {
			t.Fatal("maintenance continued after the child finished")
		}
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
	})
}

// A clock that rings after the latest delay does nothing: the cache is gone or
// beyond saving, so the count restarts with the next real call.
func TestKeepAliveClockGivesUpAfterTheLatestDelay(t *testing.T) {
	var log strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		adapter := &keepAliveTestAdapter{Adapter: run.current.dependencies.LLM}
		run.current.dependencies.LLM = adapter
		run.current.dependencies.KeepAliveAfter = 50 * time.Millisecond
		run.current.dependencies.KeepAliveLatest = 80 * time.Millisecond
		clock := &testClock{base: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
		run.current.dependencies.Now = clock.now
		run.start(t)
		run.input(t, externalEvent(t, 0, "task", "delegate the work"))
		startChildOperation(t, run, "child-op")
		run.respond(t, 0, textResponse("delegated"))
		clock.set(100 * time.Millisecond)
		synctest.Sleep(200 * time.Millisecond)
		synctest.Wait()
		if adapter.idleCount() != 0 || len(run.calls) != 1 {
			t.Fatalf("a late ring ran maintenance or a model turn: idles=%d calls=%d", adapter.idleCount(), len(run.calls))
		}
		finishChildOperation(t, run, "child-op")
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
	})
	if got := log.String(); strings.Count(got, "reason=past_latest") != 1 || !strings.Contains(got, "elapsed=100ms") {
		t.Fatalf("missing or repeated late-ring diagnostic: %q", got)
	}
}

// A notice the harness accepted and the model never saw wakes the parent once
// at the ring instead of running maintenance, and is then delivered.
func TestKeepAliveClockWakesForAnAcceptedNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		adapter := &keepAliveTestAdapter{Adapter: run.current.dependencies.LLM}
		run.current.dependencies.LLM = adapter
		run.current.dependencies.KeepAliveAfter = 50 * time.Millisecond
		run.current.dependencies.KeepAliveLatest = 2 * time.Second
		run.start(t)
		run.input(t, externalEvent(t, 0, "task", "delegate the work"))
		run.respond(t, 0, textResponse("delegated"))
		run.input(t, acceptedPeerInput(t, "accepted", "Child child-op passed the machine check"))
		if run.current.undeliveredAcceptedNotices() != 1 {
			t.Fatalf("accepted notices = %d, want 1", run.current.undeliveredAcceptedNotices())
		}
		synctest.Sleep(60 * time.Millisecond)
		synctest.Wait()
		if adapter.idleCount() != 0 {
			t.Fatal("the ring ran maintenance instead of waking the parent")
		}
		if len(run.calls) != 2 || !strings.Contains(requestDump(t, run.calls[1].request), "passed the machine check") {
			t.Fatalf("the ring did not wake the parent with the notice: calls=%d", len(run.calls))
		}
		run.respond(t, 1, textResponse("reviewed"))
		if run.current.undeliveredAcceptedNotices() != 0 {
			t.Fatalf("accepted notices after the wake = %d, want 0", run.current.undeliveredAcceptedNotices())
		}
		synctest.Sleep(200 * time.Millisecond)
		synctest.Wait()
		if len(run.calls) != 2 || adapter.idleCount() != 0 {
			t.Fatalf("the clock kept running without work: calls=%d idles=%d", len(run.calls), adapter.idleCount())
		}
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
	})
}

// User input stops the maintenance in flight, as before.
func TestKeepAliveClockStopsMaintenanceForUserInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		adapter := &keepAliveTestAdapter{Adapter: run.current.dependencies.LLM, end: make(chan struct{})}
		run.current.dependencies.LLM = adapter
		run.current.dependencies.KeepAliveAfter = 50 * time.Millisecond
		run.current.dependencies.KeepAliveLatest = 2 * time.Second
		run.start(t)
		run.input(t, externalEvent(t, 0, "task", "delegate the work"))
		startChildOperation(t, run, "child-op")
		run.respond(t, 0, textResponse("delegated"))
		synctest.Sleep(60 * time.Millisecond)
		synctest.Wait()
		_, _, contexts := adapter.idleSnapshot()
		if len(contexts) != 1 || contexts[0].Err() != nil {
			t.Fatal("maintenance did not start at the ring")
		}
		run.input(t, externalEvent(t, 1, "wake", "review the work"))
		if contexts[0].Err() == nil {
			t.Fatal("user input left the maintenance running")
		}
		if len(run.calls) != 2 {
			t.Fatalf("model calls after the user input = %d, want 2", len(run.calls))
		}
		run.respond(t, 1, textResponse("reviewed"))
		finishChildOperation(t, run, "child-op")
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
	})
}

// An ordinary ended notice is a waking input too: it stops the maintenance in
// flight and starts the parent's own turn.
func TestKeepAliveClockStopsMaintenanceForAnOrdinaryNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		adapter := &keepAliveTestAdapter{Adapter: run.current.dependencies.LLM, end: make(chan struct{})}
		run.current.dependencies.LLM = adapter
		run.current.dependencies.KeepAliveAfter = 50 * time.Millisecond
		run.current.dependencies.KeepAliveLatest = 2 * time.Second
		run.start(t)
		run.input(t, externalEvent(t, 0, "task", "delegate the work"))
		startChildOperation(t, run, "child-op")
		run.respond(t, 0, textResponse("delegated"))
		synctest.Sleep(60 * time.Millisecond)
		synctest.Wait()
		if adapter.idleCount() != 1 || idleContexts(adapter, 0).Err() != nil {
			t.Fatal("maintenance did not start at the ring")
		}
		run.input(t, progressPeerInput(t, "report", "ended", "Child child-op ended: completed"))
		if idleContexts(adapter, 0).Err() == nil {
			t.Fatal("an ordinary ended notice left the maintenance running")
		}
		if len(run.calls) != 2 || !strings.Contains(requestDump(t, run.calls[1].request), "Child child-op ended") {
			t.Fatalf("the notice did not start the parent's turn: calls=%d", len(run.calls))
		}
		run.respond(t, 1, textResponse("reviewed"))
		finishChildOperation(t, run, "child-op")
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
	})
}

// A provider without idle maintenance keeps no clock.
func TestKeepAliveClockNeedsAnIdleAdapter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		run.current.dependencies.KeepAliveAfter = 20 * time.Millisecond
		run.current.dependencies.KeepAliveLatest = time.Second
		run.start(t)
		run.input(t, externalEvent(t, 0, "task", "delegate the work"))
		startChildOperation(t, run, "child-op")
		run.respond(t, 0, textResponse("delegated"))
		synctest.Sleep(200 * time.Millisecond)
		synctest.Wait()
		if len(run.calls) != 1 || run.current.cancelIdle != nil {
			t.Fatalf("a non-idle provider ran work at the ring: calls=%d", len(run.calls))
		}
		if !reflect.DeepEqual(run.current.idleRequest, run.calls[0].request) {
			t.Fatal("the retained request changed without a real call")
		}
		finishChildOperation(t, run, "child-op")
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
	})
}
