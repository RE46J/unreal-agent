package host

import (
	"context"
	"errors"
	"sync"

	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

type serializedHistoryView struct {
	session  *Session
	guard    sessionstore.HistoryView // raw Store writes still invalidate a Coordinator restore
	prefix   *localfile.HistoryPrefix
	once     sync.Once
	err      error
	restored func()
}

func (v *serializedHistoryView) Items(ctx context.Context, id session.ID, after sessionstore.Sequence, limit int) (sessionstore.Page, error) {
	if _, err := v.guard.Items(ctx, id, 0, limit); err != nil {
		return sessionstore.Page{}, err
	}
	return v.prefix.Items(ctx, after, limit)
}
func (v *serializedHistoryView) Close() error {
	v.once.Do(func() {
		v.err = errors.Join(v.guard.Close(), v.prefix.Close())
		v.session.mu.Unlock()
		if v.restored != nil {
			v.restored()
		}
	})
	return v.err
}

// OpenHistoryView runs only during Coordinator restoration. The same Session
// mutex that serializes every canonical write is held until Close; it is released
// before permission reconciliation, recovery appends or Operation dispatch.
func (w *serializedStore) OpenHistoryView(ctx context.Context, id session.ID) (sessionstore.HistoryView, error) {
	defer startupPhase(ctx, id, "host.coordinator_read")()
	w.mu.Lock()
	if id != w.ID {
		w.mu.Unlock()
		return nil, ErrConflict
	}
	// Keep the old restore cancellation/invalidation contract, but register
	// no borrowed Items. The history itself is read by position from the log.
	guard, err := w.store.OpenHistoryItems(ctx, id, nil)
	if err != nil {
		w.mu.Unlock()
		return nil, err
	}
	if !w.historyLoaded {
		// Without a Host restore handoff there is no validated owner snapshot.
		w.store.ReleaseWriteHead(id)
	}
	prefix, err := w.store.OpenHistoryRead(ctx, id)
	if err != nil {
		w.mu.Unlock()
		return nil, errors.Join(err, guard.Close())
	}
	return &serializedHistoryView{session: w.Session, guard: guard, prefix: prefix, restored: startupPhase(ctx, id, "host.coordinator_restore")}, nil
}
