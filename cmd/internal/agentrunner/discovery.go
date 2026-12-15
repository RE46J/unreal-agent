package agentrunner

import (
	"context"
	"sync"

	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
)

// DiscoveredBackends publishes complete registrations without mutating the
// configuration maps borrowed by executing sessions. It also remembers, apart
// from the published statuses, why a route's search ended without registering:
// /model lists that route with the reason, while `unreal-agent providers` keeps
// the rows it always had.
type DiscoveredBackends struct {
	mu       sync.RWMutex
	entries  map[string]DiscoveredBackend
	statuses []modelcatalog.Provider
	searches map[string]chan struct{}
	failed   map[string]modelcatalog.AvailabilityReason
}
type DiscoveredBackend struct {
	Runtime ProviderRuntime
	Catalog func(context.Context, bool) (modelcatalog.Catalog, error)
	Check   func(context.Context) error
}

func (d *DiscoveredBackends) Register(b DiscoveredBackend) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.entries == nil {
		d.entries = make(map[string]DiscoveredBackend)
	}
	d.entries[b.Runtime.Provider.Provider] = b
	// A registered route is usable, so its earlier failure is no longer a reason.
	delete(d.failed, b.Runtime.Provider.Provider)
}
func (d *DiscoveredBackends) Lookup(id string) (DiscoveredBackend, bool) {
	if d == nil {
		return DiscoveredBackend{}, false
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	b, ok := d.entries[id]
	return b, ok
}
func (d *DiscoveredBackends) IDs() []string {
	if d == nil {
		return nil
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	ids := make([]string, 0, len(d.entries))
	for id := range d.entries {
		ids = append(ids, id)
	}
	return ids
}

func (d *DiscoveredBackends) SetStatuses(statuses []modelcatalog.Provider) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.statuses = append([]modelcatalog.Provider(nil), statuses...)
}
func (d *DiscoveredBackends) Statuses() []modelcatalog.Provider {
	if d == nil {
		return nil
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	return append([]modelcatalog.Provider(nil), d.statuses...)
}

// Fail records the closed reason a route's search ended without registering it.
// Only closed reasons cross this boundary: no error text, CLI output or path.
func (d *DiscoveredBackends) Fail(id string, reason modelcatalog.AvailabilityReason) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failed == nil {
		d.failed = make(map[string]modelcatalog.AvailabilityReason)
	}
	d.failed[id] = reason
}

// Unavailable returns the routes whose search failed, by ID.
func (d *DiscoveredBackends) Unavailable() map[string]modelcatalog.AvailabilityReason {
	if d == nil {
		return nil
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if len(d.failed) == 0 {
		return nil
	}
	out := make(map[string]modelcatalog.AvailabilityReason, len(d.failed))
	for id, reason := range d.failed {
		out[id] = reason
	}
	return out
}

// BeginSearch marks a discovery of id as in flight. Its end function clears the
// mark and releases everything waiting on it; it must run after the search has
// published or recorded its outcome, so a waiter binds what the search found.
// A second search of the same route shares the first one's mark.
func (d *DiscoveredBackends) BeginSearch(id string) func() {
	if d == nil {
		return func() {}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.searches == nil {
		d.searches = make(map[string]chan struct{})
	}
	if _, running := d.searches[id]; running {
		return func() {}
	}
	done := make(chan struct{})
	d.searches[id] = done
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.searches[id] != done {
			return
		}
		delete(d.searches, id)
		close(done)
	}
}

// AwaitDiscovery waits while id is being looked for, so a child start or a
// selection that arrives during that search binds what the search finds. It
// waits only for that search's end or for ctx; a route that is not being
// searched returns at once, and nothing else is bounded.
func (c RuntimeConfig) AwaitDiscovery(ctx context.Context, id string) error {
	if c.Discovered == nil {
		return nil
	}
	c.Discovered.mu.RLock()
	done := c.Discovered.searches[id]
	c.Discovered.mu.RUnlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// AwaitDiscoveries waits while any route is being looked for. A request that
// must read every connection to answer (a model named without a provider) is
// answered from the state after those searches, not from a partial one.
func (c RuntimeConfig) AwaitDiscoveries(ctx context.Context) error {
	if c.Discovered == nil {
		return nil
	}
	c.Discovered.mu.RLock()
	running := make([]chan struct{}, 0, len(c.Discovered.searches))
	for _, done := range c.Discovered.searches {
		running = append(running, done)
	}
	c.Discovered.mu.RUnlock()
	for _, done := range running {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
