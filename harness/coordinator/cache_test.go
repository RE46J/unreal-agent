package coordinator

import (
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
)

// The keep-alive clock sends the last real request, so its cache key and
// conversation identity travel to the maintenance call too.
func TestCacheKeyReachesGenerationAndIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		adapter := &keepAliveTestAdapter{Adapter: run.current.dependencies.LLM}
		run.current.dependencies.LLM = adapter
		run.current.dependencies.CacheKey = "shared-prefix"
		run.current.dependencies.KeepAliveAfter = 50 * time.Millisecond
		run.current.dependencies.KeepAliveLatest = time.Hour
		run.start(t)
		run.input(t, externalEvent(t, 0, "first", "work"))
		startChildOperation(t, run, "child-op")
		run.respond(t, 0, textResponse("done"))
		if len(adapter.requestSnapshot()) != 1 || adapter.idleCount() != 0 {
			t.Fatal("maintenance ran before the keep-alive delay", adapter.idleCount())
		}
		synctest.Sleep(60 * time.Millisecond)
		synctest.Wait()
		idles, options, _ := adapter.idleSnapshot()
		if len(adapter.requestSnapshot()) != 1 || len(idles) != 1 {
			t.Fatal("missing cache key propagation", len(idles))
		}
		if !reflect.DeepEqual(idles[0], run.calls[0].request) || !reflect.DeepEqual(options[1].Identity, options[0].Identity) {
			t.Fatal("maintenance did not receive the original request and identity")
		}
		if !reflect.DeepEqual(run.current.idleRequest, run.calls[0].request) {
			t.Fatal("coordinator did not retain the last real request for the next ring")
		}
		for _, opt := range options {
			if opt.CacheKey != "shared-prefix" || opt.Identity.SessionID != "session-1" {
				t.Fatal("cache key or conversation identity changed", opt)
			}
		}
		finishChildOperation(t, run, "child-op")
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
	})
}
