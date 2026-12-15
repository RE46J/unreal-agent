package agentrunner

import (
	"context"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
)

// A search that ends without a route leaves its closed reason for /model, and a
// later registration of the same route clears it (U21).
func TestDiscoveredBackendsKeepsTheReasonOfAFailedSearch(t *testing.T) {
	live := &DiscoveredBackends{}
	if unavailable := live.Unavailable(); unavailable != nil {
		t.Fatalf("a fresh registry already has reasons: %v", unavailable)
	}
	live.Fail("github-copilot", modelcatalog.CLIMissing)
	live.Fail("github-copilot", modelcatalog.AuthRequired)
	if got := live.Unavailable()["github-copilot"]; got != modelcatalog.AuthRequired {
		t.Fatalf("the kept reason = %q", got)
	}
	// The published statuses are a different list: a reason never becomes one.
	if statuses := live.Statuses(); statuses != nil {
		t.Fatalf("a reason became a status row: %v", statuses)
	}
	live.Register(DiscoveredBackend{Runtime: ProviderRuntime{Provider: provider.Selection{Version: 1, Provider: "github-copilot", Model: provider.Model{ID: "fake-copilot-1"}}}})
	if _, ok := live.Unavailable()["github-copilot"]; ok {
		t.Fatal("a registered route kept its earlier reason")
	}
}

// A route that is being looked for holds a waiter until the search ends, and a
// route that is not being looked for never waits (U21).
func TestRuntimeConfigWaitsOnlyForASearchInFlight(t *testing.T) {
	live := &DiscoveredBackends{}
	config := RuntimeConfig{Discovered: live}
	if err := config.AwaitDiscovery(t.Context(), "github-copilot"); err != nil {
		t.Fatalf("a route nobody is looking for waited: %v", err)
	}
	end := live.BeginSearch("github-copilot")
	waited := make(chan error, 1)
	go func() { waited <- config.AwaitDiscovery(t.Context(), "github-copilot") }()
	select {
	case err := <-waited:
		t.Fatalf("the waiter returned before the search ended: %v", err)
	default:
	}
	// A second search of the same route shares the first one's mark.
	if again := live.BeginSearch("github-copilot"); again == nil {
		t.Fatal("the second search has no end function")
	}
	end()
	select {
	case err := <-waited:
		if err != nil {
			t.Fatalf("the waiter ended with %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the waiter is still held after the search ended")
	}
	if err := config.AwaitDiscovery(t.Context(), "github-copilot"); err != nil {
		t.Fatalf("the route still waits after its search ended: %v", err)
	}
}

// Cancelling the request that waits (the Host stopped) ends the wait.
func TestRuntimeConfigWaitEndsWithItsContext(t *testing.T) {
	live := &DiscoveredBackends{}
	end := live.BeginSearch("github-copilot")
	defer end()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := (RuntimeConfig{Discovered: live}).AwaitDiscovery(ctx, "github-copilot"); err == nil {
		t.Fatal("a cancelled wait returned as if the search had ended")
	}
	if err := (RuntimeConfig{Discovered: live}).AwaitDiscoveries(ctx); err == nil {
		t.Fatal("a cancelled wait over every search returned as if they had ended")
	}
}

// A model named without a provider is answered from every connection, so it
// waits for every running search.
func TestRuntimeConfigWaitsForEveryRunningSearch(t *testing.T) {
	live := &DiscoveredBackends{}
	config := RuntimeConfig{Discovered: live}
	if err := config.AwaitDiscoveries(t.Context()); err != nil {
		t.Fatalf("nothing was being searched: %v", err)
	}
	end := live.BeginSearch("github-copilot")
	waited := make(chan error, 1)
	go func() { waited <- config.AwaitDiscoveries(t.Context()) }()
	select {
	case err := <-waited:
		t.Fatalf("the waiter returned before the search ended: %v", err)
	default:
	}
	end()
	if err := <-waited; err != nil {
		t.Fatalf("the waiter ended with %v", err)
	}
}
