package host

import (
	"context"
	"log/slog"
	"reflect"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

// VisitRemoteOperations observes the current RemoteJob operations and their
// revision atomically. The callback runs under Session.mu and must not retain
// or modify any Operation data, nor call back into the Session.
func (s *Session) VisitRemoteOperations(visit func(operation.Operation)) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	unload, err := s.loadStopped(context.Background())
	if err != nil {
		return s.operationRevision
	}
	defer unload()
	history := sessionHistory{Session: s}
	defer history.close()
	for id := range s.remoteOperations {
		op, ok, err := history.operationAt(context.Background(), id)
		if err != nil {
			slog.Warn("read remote Operation", "session", s.ID, "error", err)
		} else if ok {
			visit(op)
		}
	}
	return s.operationRevision
}

type remoteOperationChanges struct {
	ids map[operation.ID]struct{} // nil means the projection needs the initial snapshot
}

func (c *remoteOperationChanges) reset() { c.ids = nil }

func (c *remoteOperationChanges) mark(id operation.ID, remote bool) {
	if c.ids != nil && remote {
		c.ids[id] = struct{}{}
	}
}

// The one active subscription projection gets immutable checkpoints for
// changed RemoteJobs. A retired reader cannot consume its replacement's delta.
func (s *Session) takeSubscriptionOperationChanges(p *subscriptionProjection) (bool, []operation.Operation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.descendantUsage != p {
		return false, nil
	}
	history := sessionHistory{Session: s}
	defer history.close()
	var changes []operation.Operation
	ids := s.descendantChanges.ids
	initial := ids == nil
	if initial {
		ids = s.remoteOperations
	}
	for id := range ids {
		op, ok, err := history.operationAt(context.Background(), id)
		if err != nil {
			slog.Warn("read subscription Operation", "session", s.ID, "error", err)
		} else if ok {
			changes = append(changes, op)
		}
	}
	if initial {
		s.descendantChanges.ids = make(map[operation.ID]struct{})
	} else {
		clear(s.descendantChanges.ids)
	}
	return initial, changes
}

type subscriptionProjection struct {
	owner context.Context
	end   context.CancelCauseFunc

	once sync.Once
	read func(context.Context) (llm.SubscriptionObservations, error)
	mu   sync.Mutex
	// The lock never covers file IO. Concurrent consumers wait on the same
	// scan, and only a waiting consumer starts the next one when due.
	scanning       chan struct{}
	next           time.Time
	base, revision uint64
	latest         llm.SubscriptionObservations
}

// WatchDescendantSubscriptionUsage waits for the first projection or a new
// value, including a change to empty. Root generations distinguish resumed or
// replaced owners. Only one reader instance is constructed per Session, even
// when callers use separate viewers or gateway handlers. The factory binds
// the read-only tree projection to the owner's canonical store.
func (s *Session) WatchDescendantSubscriptionUsage(ctx context.Context, after ObservationVersion,
	newReader func(*localfile.Store, func() (bool, []operation.Operation)) (func(context.Context) (llm.SubscriptionObservations, error), func()),
) (ObservationVersion, llm.SubscriptionObservations, error) {
	s.mu.Lock()
	if s.evicted || s.descendantEnded {
		s.mu.Unlock()
		return ObservationVersion{}, nil, ErrStopped
	}
	if s.descendantUsage == nil {
		owner, end := context.WithCancelCause(s.owner.ctx)
		s.descendantUsage = &subscriptionProjection{owner: owner, end: end, base: s.descendantRevision}
	}
	p := s.descendantUsage
	s.mu.Unlock()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := context.AfterFunc(p.owner, func() { cancel(context.Cause(p.owner)) })
	defer stop()
	p.once.Do(func() {
		read, release := newReader(s.store, func() (bool, []operation.Operation) {
			return s.takeSubscriptionOperationChanges(p)
		})
		p.read = read
		context.AfterFunc(p.owner, func() {
			// No future scan can start after cancellation. Wait for the
			// old scan (if any) before removing its retained gauges.
			p.mu.Lock()
			scanning := p.scanning
			p.mu.Unlock()
			if scanning != nil {
				<-scanning
			}
			release()
		})
	})
	for {
		if err := context.Cause(ctx); err != nil {
			return ObservationVersion{}, nil, err
		}
		p.mu.Lock()
		if err := context.Cause(p.owner); err != nil {
			p.mu.Unlock()
			return ObservationVersion{}, nil, err
		}
		version := ObservationVersion{Generation: s.Generation, Revision: p.base + p.revision}
		if p.revision != 0 && version != after {
			latest := p.latest.Clone()
			p.mu.Unlock()
			return version, latest, nil
		}
		if scanning := p.scanning; scanning != nil {
			p.mu.Unlock()
			select {
			case <-ctx.Done():
			case <-scanning:
			}
			continue
		}
		if delay := time.Until(p.next); delay > 0 {
			p.mu.Unlock()
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
			continue
		}
		p.scanning = make(chan struct{})
		p.next = time.Now().Add(time.Second)
		p.mu.Unlock()

		latest, err := p.read(ctx)
		p.mu.Lock()
		if err != nil {
			p.next = time.Time{} // another waiter can finish a canceled scan
		} else if p.revision == 0 || !reflect.DeepEqual(latest, p.latest) {
			p.latest = latest
			p.revision++
		}
		close(p.scanning)
		p.scanning = nil
		p.mu.Unlock()
		if err != nil {
			return ObservationVersion{}, nil, err
		}
	}
}

// Caller holds s.mu. Ending the projection drops its callbacks as well as
// canceling in-flight watches; they may hold the owner or the read store.
func (s *Session) endDescendantUsage() {
	s.descendantEnded = true
	if p := s.descendantUsage; p != nil {
		p.mu.Lock()
		p.end(ErrStaleGeneration)
		// A reopened read-only view still has the same Session generation.
		// Do not reuse a revision that a viewer may have already observed.
		s.descendantRevision = p.base + p.revision
		p.mu.Unlock()
		s.descendantUsage = nil
	}
}
