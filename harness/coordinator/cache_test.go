package coordinator

import (
	"context"
	"reflect"
	"testing"
	"testing/synctest"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
)

type cacheTestAdapter struct {
	llm.Adapter
	requests, idle []llm.RequestOptions
	idleRequest    llm.Request
}

func (a *cacheTestAdapter) Respond(ctx context.Context, request llm.Request, opt llm.RequestOptions) (llm.Response, error) {
	a.requests = append(a.requests, opt)
	return a.Adapter.Respond(ctx, request, opt)
}

func (a *cacheTestAdapter) Idle(_ context.Context, request llm.Request, opt llm.RequestOptions) {
	a.idle = append(a.idle, opt)
	a.idleRequest = request
}

func TestCacheKeyReachesGenerationAndIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		adapter := &cacheTestAdapter{Adapter: run.current.dependencies.LLM}
		run.current.dependencies.LLM = adapter
		run.current.dependencies.CacheKey = "shared-prefix"
		run.start(t)
		run.input(t, externalEvent(t, 0, "first", "work"))
		run.respond(t, 0, textResponse("done"))
		if len(adapter.requests) != 1 || len(adapter.idle) != 1 {
			t.Fatal("missing cache key propagation", adapter.requests, adapter.idle)
		}
		if !reflect.DeepEqual(adapter.idleRequest, run.calls[0].request) || !reflect.DeepEqual(adapter.idle[0].Identity, adapter.requests[0].Identity) {
			t.Fatal("maintenance did not receive the original request and identity")
		}
		if !reflect.DeepEqual(run.current.idleRequest, llm.Request{}) || run.current.idleOptions.CacheKey != "" {
			t.Fatal("coordinator still retains consumed maintenance state")
		}
		for _, opt := range append(adapter.requests, adapter.idle...) {
			if opt.CacheKey != "shared-prefix" || opt.Identity.SessionID != "session-1" {
				t.Fatal("cache key or conversation identity changed", opt)
			}
		}
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
	})
}
