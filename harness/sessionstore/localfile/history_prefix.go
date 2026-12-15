package localfile

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"sync"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// HistoryPrefix reads a fixed committed boundary on one canonical inode.
// It owns no decoded history; callers close it when done.
type HistoryPrefix struct {
	mu        sync.RWMutex
	file      RecordFile
	size      int64
	last      sessionstore.Sequence
	items     []int64
	inherited sessionstore.Sequence

	// Frozen reads copy the mutable latest locations. Serialized reads
	// borrow them, and stopped reads own their independently replayed index.
	operations map[operation.ID]operationLocation
	positions  map[operation.ID]int
	latest     []operationLocation
}

// OpenHistoryPrefix captures the positions while the caller owns the writer
// lease and serializes with appends. The subsequent reads can run while the
// writer appends: it never rewrites the captured prefix.
func (s *Store) OpenHistoryPrefix(ctx context.Context, id session.ID) (*HistoryPrefix, error) {
	return s.openHistoryRead(ctx, id, true)
}

// OpenHistoryRead borrows the writer's positions without copying the latest
// Operation index. The caller holds the writer lease and serializes with all
// writes from open through Close. Use OpenHistoryPrefix for concurrent appends.
func (s *Store) OpenHistoryRead(ctx context.Context, id session.ID) (*HistoryPrefix, error) {
	return s.openHistoryRead(ctx, id, false)
}

func (s *Store) openHistoryRead(ctx context.Context, id session.ID, freeze bool) (*HistoryPrefix, error) {
	if _, _, err := s.loadWriteState(ctx, id); err != nil {
		return nil, err
	}
	cached, _ := s.cachedWriteState(id)
	index := cached.restoreIndex
	v := newHistoryPrefix(cached.committedSize, index)
	if freeze {
		// Item positions are append-only; latest Operation positions are not.
		v.operations = make(map[operation.ID]operationLocation, len(cached.head.operationPositions))
		for id, pos := range cached.head.operationPositions {
			if err := context.Cause(ctx); err != nil {
				return nil, err
			}
			v.operations[id] = index.operations[pos]
		}
	} else {
		v.positions, v.latest = cached.head.operationPositions, index.operations
	}
	f, err := s.OpenRecord(id)
	if err != nil {
		return nil, err
	}
	v.file = f
	return v, nil
}

// ReadStoppedHistory replays the same stopped boundary as ReadSnapshotPrefix
// and returns a reader on that same inode. It never seeds the writer cache;
// the caller owns the decoded values and must Close the returned prefix.
func (s *Store) ReadStoppedHistory(ctx context.Context, snapshot sessionstore.Snapshot, size int64) ([]sessionstore.Item, []operation.Operation, *HistoryPrefix, error) {
	index := &restoreIndex{}
	state, f, err := s.replayStoppedPrefix(ctx, snapshot, size, index)
	if err != nil {
		return nil, nil, nil, err
	}
	v := newHistoryPrefix(size, index)
	v.file, v.positions, v.latest = f, state.operationPositions, index.operations
	return state.Items, state.Operations, v, nil
}

// replayStoppedPrefix leaves its descriptor open on success so the indexed
// reader can use the same inode even if the path is subsequently replaced.
func (s *Store) replayStoppedPrefix(ctx context.Context, snapshot sessionstore.Snapshot, size int64, index *restoreIndex) (_ storedState, _ RecordFile, err error) {
	if err := context.Cause(ctx); err != nil {
		return storedState{}, nil, err
	}
	f, err := s.OpenRecord(snapshot.Session.ID)
	if err != nil {
		return storedState{}, nil, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
		}
	}()
	encoded, err := io.ReadAll(io.LimitReader(f, size))
	if err != nil {
		return storedState{}, nil, err
	}
	state, committed, err := replayLog(encoded, storedState{}, 0, index)
	if err != nil {
		return storedState{}, nil, err
	}
	if state.Snapshot.Session.ID != snapshot.Session.ID || !state.Snapshot.Session.CreatedAt.Equal(snapshot.Session.CreatedAt) || committed != size {
		return storedState{}, nil, fmt.Errorf("stopped session record boundary changed")
	}
	return state, f, nil
}

func newHistoryPrefix(size int64, index *restoreIndex) *HistoryPrefix {
	return &HistoryPrefix{size: size, last: sessionstore.Sequence(len(index.items)), items: index.items, inherited: index.inherited}
}

// Last is the item boundary captured at open, including after Close.
func (v *HistoryPrefix) Last() sessionstore.Sequence { return v.last }

func (v *HistoryPrefix) Items(ctx context.Context, after sessionstore.Sequence, limit int) (sessionstore.Page, error) {
	if limit <= 0 {
		return sessionstore.Page{}, fmt.Errorf("item page limit must be positive")
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	if err := v.checkOpen(ctx); err != nil {
		return sessionstore.Page{}, err
	}
	start := min(after, v.last)
	end := min(start+sessionstore.Sequence(limit), v.last)
	page := sessionstore.Page{NextAfter: after, More: end < v.last}
	if end > start {
		page.Items = make([]sessionstore.Item, 0, end-start)
		reader := newIndexedRecordReader(v.file, v.size, v.items, v.inherited)
		for seq := start + 1; seq <= end; seq++ {
			if err := context.Cause(ctx); err != nil {
				return sessionstore.Page{}, err
			}
			item, err := reader.item(seq)
			if err != nil {
				return sessionstore.Page{}, err
			}
			page.Items = append(page.Items, item)
		}
		page.NextAfter = end
	}
	return page, nil
}

func (v *HistoryPrefix) Operation(ctx context.Context, id operation.ID) (operation.Operation, bool, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if err := v.checkOpen(ctx); err != nil {
		return operation.Operation{}, false, err
	}
	loc, ok := v.operationLocation(id)
	if !ok {
		return operation.Operation{}, false, nil
	}
	reader := newIndexedRecordReader(v.file, v.size, v.items, v.inherited)
	op, err := reader.operation(id, loc)
	return op, err == nil, err
}

func (v *HistoryPrefix) operationLocation(id operation.ID) (operationLocation, bool) {
	if v.operations != nil {
		loc, ok := v.operations[id]
		return loc, ok
	}
	if pos, ok := v.positions[id]; ok {
		return v.latest[pos], true
	}
	return operationLocation{}, false
}

func (v *HistoryPrefix) checkOpen(ctx context.Context) error {
	if v.file == nil {
		return ErrRestoreViewClosed
	}
	return context.Cause(ctx)
}

func (v *HistoryPrefix) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.file == nil {
		return nil
	}
	err := v.file.Close()
	v.file, v.items, v.operations, v.positions, v.latest = nil, nil, nil, nil, nil
	return err
}

// readIndexedOperation is used by the serialized writer when an observation
// needs the payload of an Operation whose terminal State is no longer cached.
func (s *Store) readIndexedOperation(sessionID session.ID, id operation.ID, size int64, index *restoreIndex, pos int) (operation.Operation, error) {
	f, err := s.OpenRecord(sessionID)
	if err != nil {
		return operation.Operation{}, err
	}
	defer f.Close()
	reader := newIndexedRecordReader(f, size, index.items, index.inherited)
	return reader.operation(id, index.operations[pos])
}

type indexedRecordReader struct {
	file      RecordFile
	size      int64
	items     []int64
	inherited sessionstore.Sequence
	input     *bufio.Reader
	next      int64
}

func newIndexedRecordReader(file RecordFile, size int64, items []int64, inherited sessionstore.Sequence) indexedRecordReader {
	return indexedRecordReader{file: file, size: size, items: items, inherited: inherited, input: bufio.NewReader(nil), next: -1}
}

func (r *indexedRecordReader) line(offset int64) ([]byte, error) {
	if r.next != offset {
		r.input.Reset(io.NewSectionReader(r.file, offset, r.size-offset))
	}
	line, err := r.input.ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		var long []byte
		for err == bufio.ErrBufferFull {
			long = append(long, line...)
			line, err = r.input.ReadSlice('\n')
		}
		line = append(long, line...)
	}
	if err != nil {
		return nil, fmt.Errorf("read indexed record at %d: %w", offset, err)
	}
	r.next = offset + int64(len(line))
	return line[:len(line)-1], nil
}

func (r *indexedRecordReader) item(seq sessionstore.Sequence) (sessionstore.Item, error) {
	line, err := r.line(r.items[seq-1])
	if err != nil {
		return sessionstore.Item{}, err
	}
	return decodeIndexedItem(line, seq, r.inherited)
}

func (r *indexedRecordReader) operation(id operation.ID, loc operationLocation) (op operation.Operation, err error) {
	if loc.Sequence == 0 {
		line, err := r.line(loc.Offset)
		if err != nil {
			return operation.Operation{}, err
		}
		op, err = decodeIndexedOperation(line)
		if err != nil {
			return operation.Operation{}, err
		}
	} else {
		item, err := r.item(loc.Sequence)
		if err != nil {
			return operation.Operation{}, err
		}
		op, err = loc.fromItem(item)
		if err != nil {
			return operation.Operation{}, err
		}
	}
	if op.ID != id {
		return operation.Operation{}, fmt.Errorf("indexed operation %q does not match %q", op.ID, id)
	}
	return op, nil
}
