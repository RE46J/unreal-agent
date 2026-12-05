package host

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

// Match the viewer's existing recent transcript window. This is a cache, not
// a history page limit: every older item is still readable from the log.
const recentHistoryItems = 128

func (s *Session) cacheItem(item sessionstore.Item) {
	s.lastItem = item.Sequence
	if len(s.items) < recentHistoryItems {
		s.items = append(s.items, item)
	} else {
		s.items[(item.Sequence-1)%recentHistoryItems] = item
	}
}

// cachedItems returns the requested range in canonical order. The resident
// tail's backing array must never escape the Session mutex.
func (s *Session) cachedItems(after sessionstore.Sequence, limit int) (sessionstore.Page, bool) {
	start := min(after, s.lastItem)
	end := start + min(sessionstore.Sequence(limit), s.lastItem-start)
	page := sessionstore.Page{NextAfter: after, More: end < s.lastItem}
	if start == end {
		return page, true
	}
	if start < s.lastItem-sessionstore.Sequence(len(s.items)) {
		return sessionstore.Page{}, false
	}
	page.Items = make([]sessionstore.Item, 0, end-start)
	for seq := start + 1; seq <= end; seq++ {
		page.Items = append(page.Items, s.items[(seq-1)%sessionstore.Sequence(len(s.items))])
	}
	page.NextAfter = end
	return page, true
}

// stoppedHistory owns the stopped generation's inode and byte boundary. A
// streaming reader can finish after detach, resume, or a later stopped write.
// New references are taken under Session.mu; release can run outside it.
type stoppedHistory struct {
	*localfile.HistoryPrefix
	refs atomic.Int64
}

func (h *stoppedHistory) retain() { h.refs.Add(1) }
func (h *stoppedHistory) release() error {
	if h.refs.Add(-1) == 0 {
		return h.Close()
	}
	return nil
}

func (s *Session) setStoppedHistory(prefix *localfile.HistoryPrefix) {
	if s.stoppedHistory != nil {
		_ = s.stoppedHistory.release()
	}
	s.stoppedHistory = nil
	if prefix != nil {
		s.stoppedHistory = &stoppedHistory{HistoryPrefix: prefix}
		s.stoppedHistory.retain()
	}
}

// sessionHistory borrows the Session's projections under its mutex. Open a
// canonical prefix lazily: a recent page without older linkage needs no I/O.
type sessionHistory struct {
	*Session
	prefix *localfile.HistoryPrefix // owned, not the borrowed stopped prefix
}

func (r *sessionHistory) open(ctx context.Context) (*localfile.HistoryPrefix, error) {
	if r.stoppedHistory != nil {
		return r.stoppedHistory.HistoryPrefix, nil
	}
	if r.prefix == nil && r.store != nil {
		var prefix *localfile.HistoryPrefix
		var err error
		if !r.running && r.stoppedSize != 0 {
			_, _, prefix, err = r.store.ReadStoppedHistory(ctx, r.snapshot, r.stoppedSize)
		} else {
			prefix, err = r.store.OpenHistoryRead(ctx, r.ID)
		}
		if err != nil {
			return nil, err
		}
		r.prefix = prefix
	}
	return r.prefix, nil
}

func (r *sessionHistory) close() {
	if r.prefix != nil {
		_ = r.prefix.Close()
	}
}

func (r *sessionHistory) itemsPage(ctx context.Context, after sessionstore.Sequence, limit int) (sessionstore.Page, error) {
	if err := context.Cause(ctx); err != nil {
		return sessionstore.Page{}, err
	}
	if page, ok := r.cachedItems(after, limit); ok {
		return page, nil
	}
	p, err := r.open(ctx)
	if err != nil {
		return sessionstore.Page{}, err
	}
	if p == nil {
		return sessionstore.Page{}, fmt.Errorf("history outside the resident transcript")
	}
	return p.Items(ctx, after, limit)
}

func readHistoryItem(ctx context.Context, items func(context.Context, sessionstore.Sequence, int) (sessionstore.Page, error), seq sessionstore.Sequence) (sessionstore.Item, error) {
	page, err := items(ctx, seq-1, 1)
	if err != nil {
		return sessionstore.Item{}, err
	}
	if len(page.Items) != 1 || page.Items[0].Sequence != seq {
		return sessionstore.Item{}, fmt.Errorf("history item %d not found", seq)
	}
	return page.Items[0], nil
}

func (r *sessionHistory) itemAt(ctx context.Context, seq sessionstore.Sequence) (sessionstore.Item, error) {
	return readHistoryItem(ctx, r.itemsPage, seq)
}

func receiptOperation(item sessionstore.Item, id operation.ID) (operation.Operation, bool) {
	if status, ok := item.Data.(sessionstore.ToolCallStatus); ok {
		for i := len(status.Operations) - 1; i >= 0; i-- {
			if op := status.Operations[i]; op.ID == id {
				return op, true
			}
		}
	}
	return operation.Operation{}, false
}

func (r *sessionHistory) operationAt(ctx context.Context, id operation.ID) (operation.Operation, bool, error) {
	if op, ok := r.operations[id]; ok {
		return op, true, nil
	}
	seq, ok := r.terminalOperations[id]
	if !ok {
		return operation.Operation{}, false, nil
	}
	if seq != 0 {
		item, err := r.itemAt(ctx, seq)
		if err != nil {
			return operation.Operation{}, false, err
		}
		op, ok := receiptOperation(item, id)
		return op, ok, nil
	}
	p, err := r.open(ctx)
	if err != nil || p == nil {
		return operation.Operation{}, false, err
	}
	return p.Operation(ctx, id)
}
