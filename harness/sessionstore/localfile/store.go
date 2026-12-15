// Package localfile persists session history and operation state in local files.
package localfile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

const sessionFileSuffix = ".session.jsonl"

type cachedWriteState struct {
	head          sessionHead
	committedSize int64
	restoreIndex  *restoreIndex
}

type Store struct {
	restoreView          atomic.Pointer[RestoreView]
	directory            string
	writeStateCacheMutex sync.Mutex
	writeStateCache      map[session.ID]cachedWriteState
	observers            map[sessionstore.ObserverID]sessionstore.Observer
	observerOrder        []sessionstore.ObserverID
}

var _ sessionstore.Store = (*Store)(nil)

func New(directory string) (*Store, error) {
	if strings.TrimSpace(directory) == "" {
		return nil, fmt.Errorf("session store directory is empty")
	}
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return nil, fmt.Errorf("resolve session store directory: %w", err)
	}
	if err := os.MkdirAll(absolute, 0o700); err != nil {
		return nil, fmt.Errorf("create session store directory: %w", err)
	}
	return newStore(absolute), nil
}

// OpenExisting opens the layout for observation without creating any files.
func OpenExisting(directory string) (*Store, error) {
	if strings.TrimSpace(directory) == "" {
		return nil, fmt.Errorf("session store directory is empty")
	}
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(absolute); err != nil {
		return nil, err
	} else if !info.IsDir() {
		return nil, fmt.Errorf("session store is not a directory: %s", absolute)
	}
	return newStore(absolute), nil
}

func newStore(absolute string) *Store {
	return &Store{
		directory:       absolute,
		writeStateCache: make(map[session.ID]cachedWriteState),
		observers:       make(map[sessionstore.ObserverID]sessionstore.Observer),
	}
}

func (store *Store) AddObserver(observer sessionstore.Observer) sessionstore.ObserverID {
	if observer == nil {
		return uuid.Nil()
	}
	id := uuid.New()
	store.observers[id] = observer
	store.observerOrder = append(store.observerOrder, id)
	return id
}

func (store *Store) RemoveObserver(id sessionstore.ObserverID) {
	delete(store.observers, id)
}

func (store *Store) Create(ctx context.Context, id session.ID) (sessionstore.Snapshot, error) {
	if err := validateSessionID(id); err != nil {
		return sessionstore.Snapshot{}, err
	}
	if err := context.Cause(ctx); err != nil {
		return sessionstore.Snapshot{}, err
	}

	state := newStoredState(id, time.Now().UTC())
	if err := store.publishInitialState(state); err != nil {
		return sessionstore.Snapshot{}, fmt.Errorf("create session %q: %w", id, err)
	}
	return state.Snapshot, nil
}

func (store *Store) Inspect(ctx context.Context, id session.ID) (sessionstore.Snapshot, error) {
	state, _, err := store.readState(ctx, id)
	if err != nil {
		return sessionstore.Snapshot{}, err
	}
	return state.Snapshot, nil
}

// ReadSnapshot decodes one committed log for a read-only observer. The returned
// values belong to the caller; no writer lease or persistent restore view is
// acquired, and all metadata/history/operations come from the same read.
func (store *Store) ReadSnapshot(ctx context.Context, id session.ID) (sessionstore.Snapshot, []sessionstore.Item, []operation.Operation, error) {
	state, _, err := store.readState(ctx, id)
	if err != nil {
		return sessionstore.Snapshot{}, nil, nil, err
	}
	return state.Snapshot, state.Items, state.Operations, nil
}

// ReadSnapshotPrefix reads the committed byte boundary captured by a stopped
// owner. Later appends, including a concurrent resume, are not part of it.
// Like ReadSnapshot it does not acquire a writer or seed a write cache.
func (store *Store) ReadSnapshotPrefix(ctx context.Context, snapshot sessionstore.Snapshot, size int64) ([]sessionstore.Item, []operation.Operation, error) {
	state, f, err := store.replayStoppedPrefix(ctx, snapshot, size, nil)
	if err != nil {
		return nil, nil, err
	}
	_ = f.Close()
	return state.Items, state.Operations, nil
}

// SnapshotReadStats is populated during the ordinary replay. ReadBytes
// includes an incomplete tail and bytes read before a read/decode failure.
// ItemRecordBytes is a disk-size proxy for history payload, not a heap size.
type SnapshotReadStats struct {
	ReadBytes, ItemRecordBytes, StateBytes int64
}

func (store *Store) ReadSnapshotMeasured(ctx context.Context, id session.ID) (sessionstore.Snapshot, []sessionstore.Item, []operation.Operation, SnapshotReadStats, error) {
	var stats SnapshotReadStats
	state, _, err := store.readStateMeasured(ctx, id, &stats)
	return state.Snapshot, state.Items, state.Operations, stats, err
}

func (store *Store) Items(
	ctx context.Context,
	id session.ID,
	after sessionstore.Sequence,
	limit int,
) (sessionstore.Page, error) {
	if limit <= 0 {
		return sessionstore.Page{}, fmt.Errorf("item page limit must be positive")
	}

	state, _, err := store.readState(ctx, id)
	if err != nil {
		return sessionstore.Page{}, err
	}
	start := min(uint64(after), uint64(len(state.Items)))
	end := min(start+uint64(limit), uint64(len(state.Items)))
	items := append([]sessionstore.Item(nil), state.Items[start:end]...)
	nextAfter := after
	if len(items) > 0 {
		nextAfter = items[len(items)-1].Sequence
	}
	return sessionstore.Page{
		Items:     items,
		NextAfter: nextAfter,
		More:      end < uint64(len(state.Items)),
	}, nil
}

func (store *Store) AppendInput(ctx context.Context, id session.ID, input inbox.Input) error {
	_, err := store.AppendInputRecorded(ctx, id, input)
	return err
}

func (store *Store) AppendInputRecorded(ctx context.Context, id session.ID, input inbox.Input) (sessionstore.Sequence, error) {
	head, committedSize, err := store.loadWriteState(ctx, id)
	if err != nil {
		return 0, err
	}
	item, err := head.appendInput(input, time.Now().UTC())
	if err != nil {
		return 0, err
	}
	if err := store.append(id, head, committedSize, recordItem, itemRecord{
		Item: item,
	}); err != nil {
		return 0, err
	}
	store.notifyObservers(id, item)
	return item.Sequence, nil
}

func (store *Store) AppendTurn(ctx context.Context, id session.ID, turn session.Turn) error {
	head, committedSize, err := store.loadWriteState(ctx, id)
	if err != nil {
		return err
	}
	item, err := head.appendTurn(turn, time.Now().UTC())
	if err != nil {
		return err
	}
	if err := store.append(id, head, committedSize, recordItem, itemRecord{
		Item: item,
	}); err != nil {
		return err
	}
	store.notifyObservers(id, item)
	return nil
}

func (store *Store) AppendModelResponse(
	ctx context.Context,
	id session.ID,
	response sessionstore.ModelResponse,
) error {
	head, committedSize, err := store.loadWriteState(ctx, id)
	if err != nil {
		return err
	}
	item, err := head.appendModelResponse(response, time.Now().UTC())
	if err != nil {
		return err
	}
	if err := store.append(id, head, committedSize, recordItem, itemRecord{
		Item: item,
	}); err != nil {
		return err
	}
	store.notifyObservers(id, item)
	return nil
}

func (store *Store) AppendToolCallStatus(
	ctx context.Context,
	id session.ID,
	status sessionstore.ToolCallStatus,
) error {
	head, committedSize, err := store.loadWriteState(ctx, id)
	if err != nil {
		return err
	}
	operations := status.Operations
	status.Operations = nil
	item, err := head.appendToolCallStatus(status, operations, time.Now().UTC())
	if err != nil {
		return err
	}
	if err := store.append(id, head, committedSize, recordItem, itemRecord{
		Item:       item,
		Operations: operations,
	}); err != nil {
		return err
	}
	status.Operations = operations
	item.Data = status
	store.notifyObservers(id, item)
	return nil
}

func (store *Store) SaveOperation(
	ctx context.Context,
	id session.ID,
	value operation.Operation,
) error {
	_, err := store.SaveOperationRecorded(ctx, id, value)
	return err
}

func (store *Store) SaveOperationRecorded(ctx context.Context, id session.ID, value operation.Operation) (record.Locator, error) {
	if err := validateOperation(value); err != nil {
		return "", err
	}
	head, committedSize, err := store.loadWriteState(ctx, id)
	if err != nil {
		return "", err
	}
	r := operationRecord{Operation: value}
	if terminalOperationStatus(value.Status) {
		r.RecordedAt = time.Now().UTC()
	}
	err = store.append(
		id,
		head,
		committedSize,
		recordOperation,
		r,
	)
	if err != nil {
		return "", err
	}
	return record.Address{Kind: record.OperationCheckpoint, Session: string(id), Operation: string(value.ID), Offset: committedSize}.Locator(), nil
}

func (store *Store) Resume(ctx context.Context, id session.ID) (sessionstore.ResumeState, error) {
	state, _, err := store.readState(ctx, id)
	if err != nil {
		return sessionstore.ResumeState{}, err
	}
	return state.resume(), nil
}

func (store *Store) Fork(
	ctx context.Context,
	id session.ID,
	parentID session.ID,
	previousTurnID session.TurnID,
) (sessionstore.Snapshot, error) {
	if err := validateSessionID(id); err != nil {
		return sessionstore.Snapshot{}, err
	}
	if id == parentID {
		return sessionstore.Snapshot{}, fmt.Errorf("fork session %q onto itself", id)
	}
	parent, _, err := store.readState(ctx, parentID)
	if err != nil {
		return sessionstore.Snapshot{}, fmt.Errorf("fork parent %q: %w", parentID, err)
	}
	state, err := forkStoredState(parent, id, previousTurnID, time.Now().UTC())
	if err != nil {
		return sessionstore.Snapshot{}, err
	}
	if err := store.publishInitialState(state); err != nil {
		return sessionstore.Snapshot{}, fmt.Errorf("fork session %q: %w", id, err)
	}
	store.notifyObservers(id, state.Items[len(state.Items)-1])
	return state.Snapshot, nil
}

func (store *Store) notifyObservers(id session.ID, item sessionstore.Item) {
	for _, observerID := range store.observerOrder {
		if observer, exists := store.observers[observerID]; exists {
			observer(id, item)
		}
	}
}

func (store *Store) readState(
	ctx context.Context,
	id session.ID,
) (storedState, int64, error) {
	return store.readStateMeasured(ctx, id, nil)
}

func (store *Store) readStateMeasured(ctx context.Context, id session.ID, stats *SnapshotReadStats) (storedState, int64, error) {
	return store.readStateIndexed(ctx, id, stats, nil)
}

func (store *Store) readStateIndexed(ctx context.Context, id session.ID, stats *SnapshotReadStats, index *restoreIndex) (storedState, int64, error) {
	if err := validateSessionID(id); err != nil {
		return storedState{}, 0, err
	}
	if err := context.Cause(ctx); err != nil {
		return storedState{}, 0, err
	}
	encoded, err := store.readRecord(id)
	if stats != nil {
		stats.ReadBytes = int64(len(encoded))
	}
	if err != nil {
		return storedState{}, 0, fmt.Errorf("read session %q: %w", id, err)
	}
	state, committedSize, err := replayMeasuredLog(encoded, storedState{}, 0, index, stats)
	if err != nil {
		return storedState{}, 0, fmt.Errorf("read session %q: %w", id, err)
	}
	if state.Snapshot.Session.ID != id {
		return storedState{}, 0, fmt.Errorf(
			"read session %q: file contains session %q",
			id,
			state.Snapshot.Session.ID,
		)
	}
	return state, committedSize, nil
}

func (store *Store) loadWriteState(
	ctx context.Context,
	id session.ID,
) (sessionHead, int64, error) {
	if err := validateSessionID(id); err != nil {
		return sessionHead{}, 0, err
	}
	if err := context.Cause(ctx); err != nil {
		return sessionHead{}, 0, err
	}
	if head, committedSize, ok := store.getCachedWriteState(id); ok {
		return head, committedSize, nil
	}
	index := &restoreIndex{}
	state, committedSize, err := store.readStateIndexed(ctx, id, nil, index)
	if err != nil {
		return sessionHead{}, 0, err
	}
	for pos, op := range state.Operations {
		state.Operations[pos] = writeHeadOperation(op)
	}
	store.setCachedWriteState(id, cachedWriteState{head: state.sessionHead, committedSize: committedSize, restoreIndex: index})
	return state.sessionHead, committedSize, nil
}

func (store *Store) publishInitialState(state storedState) error {
	if _, err := store.ArchiveIndex(state.Snapshot.Session.ID); err == nil {
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := store.invalidateRestoreView(state.Snapshot.Session.ID); err != nil {
		return err
	}
	encoded, err := encodeInitialLog(state.Snapshot.Session, state.Items)
	if err != nil {
		return err
	}
	// A second replacement can reuse the first log's inode. Do not let a
	// saved prefix from that generation look like an append to the new log.
	path := store.sessionPath(state.Snapshot.Session.ID)
	_ = os.Remove(path + recordIndexSuffix)
	if err := publishFile(store.directory, path, encoded); err != nil {
		store.evictCachedWriteState(state.Snapshot.Session.ID)
		return err
	}
	// Initial logs have only the header and items. Fork creation writes no
	// owned operations: inherited statuses and intents are history only.
	index := &restoreIndex{items: make([]int64, 0, len(state.Items))}
	offset := int64(bytes.IndexByte(encoded, '\n') + 1)
	for _, item := range state.Items {
		index.items = append(index.items, offset)
		if item.Kind == sessionstore.ItemFork {
			index.inherited = item.Sequence
		}
		offset += int64(bytes.IndexByte(encoded[offset:], '\n') + 1)
	}
	store.setCachedWriteState(state.Snapshot.Session.ID, cachedWriteState{head: state.sessionHead, committedSize: int64(len(encoded)), restoreIndex: index})
	return nil
}

func (store *Store) append(
	id session.ID,
	head sessionHead,
	committedSize int64,
	kind recordType,
	value any,
) error {
	cached, _ := store.cachedWriteState(id)
	index := cached.restoreIndex
	var projectErr error
	switch r := value.(type) {
	case itemRecord:
		o := head.contextObserver(r.Item.RecordedAt)
		o.readOperation = func(id operation.ID) (operation.Operation, error) {
			return store.readIndexedOperation(head.Snapshot.Session.ID, id, committedSize, index, head.operationPositions[id])
		}
		o.observeItem(r)
		projectErr = o.err
	case operationRecord:
		projectErr = head.applyOperationRecord(r, committedSize)
	}
	if projectErr != nil {
		store.evictCachedWriteState(id)
		return projectErr
	}
	if err := store.invalidateRestoreView(id); err != nil {
		store.evictCachedWriteState(id)
		return err
	}
	encoded, err := encodeRecord(kind, value)
	if err != nil {
		store.evictCachedWriteState(id)
		return err
	}
	path, err := store.ResolveSessionPath(id)
	if err != nil {
		store.evictCachedWriteState(id)
		return err
	}
	// A continuation already owns the writer lease. Materialize an archived
	// gzip only on the first write, never for observation or a lease probe.
	if path != store.sessionPath(id) {
		if err := restoreForAppend(path); err != nil {
			store.evictCachedWriteState(id)
			return err
		}
	}
	if err := appendFile(path, committedSize, encoded); err != nil {
		store.evictCachedWriteState(id)
		return err
	}
	switch r := value.(type) {
	case itemRecord:
		for pos := len(index.operations); pos < len(head.Operations); pos++ {
			head.Operations[pos] = writeHeadOperation(head.Operations[pos])
		}
		index.addItem(committedSize, r.Item.Sequence, len(head.Operations))
	case operationRecord:
		pos := head.operationPositions[r.Operation.ID]
		head.Operations[pos] = writeHeadOperation(r.Operation)
		index.operations[pos] = operationLocation{Offset: committedSize}
	}
	store.setCachedWriteState(id, cachedWriteState{head: head, committedSize: committedSize + int64(len(encoded)), restoreIndex: index})
	if index.prefix != nil {
		index.prefix.Write(encoded)
		index.appends++
		if index.appends >= restoreCheckpointInterval {
			if err := store.SaveRestoreCheckpoint(id); err != nil {
				slog.Debug("save restore checkpoint", "session", id, "error", err)
			}
		}
	}
	return nil
}

func (store *Store) getCachedWriteState(id session.ID) (sessionHead, int64, bool) {
	cached, ok := store.cachedWriteState(id)
	return cached.head, cached.committedSize, ok
}

func (store *Store) cachedWriteState(id session.ID) (cachedWriteState, bool) {
	store.writeStateCacheMutex.Lock()
	defer store.writeStateCacheMutex.Unlock()
	cached, ok := store.writeStateCache[id]
	return cached, ok
}

func (store *Store) setCachedWriteState(id session.ID, cached cachedWriteState) {
	store.writeStateCacheMutex.Lock()
	store.writeStateCache[id] = cached
	store.writeStateCacheMutex.Unlock()
}

func (store *Store) evictCachedWriteState(id session.ID) {
	store.writeStateCacheMutex.Lock()
	delete(store.writeStateCache, id)
	store.writeStateCacheMutex.Unlock()
}

func (store *Store) sessionPath(id session.ID) string {
	return filepath.Join(store.directory, sessionFilename(id))
}

func sessionFilename(id session.ID) string {
	return string(id) + sessionFileSuffix
}

func publishFile(directory, target string, data []byte) (err error) {
	temporary, err := os.CreateTemp(directory, ".session-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary session file: %w", err)
	}
	temporaryPath := temporary.Name()
	defer func() {
		if temporaryPath == "" {
			return
		}
		removeErr := os.Remove(temporaryPath)
		if removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}()

	if err := persistTemporary(temporary, data); err != nil {
		return err
	}

	if err := os.Rename(temporaryPath, target); err != nil {
		return fmt.Errorf("publish session file: %w", err)
	}
	temporaryPath = ""
	return syncDirectory(directory)
}

func appendFile(path string, committedSize int64, data []byte) (err error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return fmt.Errorf("open session log for append: %w", err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close session log: %w", closeErr))
		}
	}()
	if err := file.Truncate(committedSize); err != nil {
		return fmt.Errorf("discard incomplete session record: %w", err)
	}
	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("append session record: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync session log: %w", err)
	}
	return nil
}

func persistTemporary(file *os.File, data []byte) (err error) {
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close temporary session file: %w", closeErr))
		}
	}()
	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("write temporary session file: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync temporary session file: %w", err)
	}
	return nil
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open session store directory for sync: %w", err)
	}
	return syncDirectoryFile(directory)
}

func syncDirectoryFile(directory *os.File) (err error) {
	defer func() {
		if closeErr := directory.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close session store directory: %w", closeErr))
		}
	}()
	if err := directory.Sync(); err != nil {
		return fmt.Errorf("sync session store directory: %w", err)
	}
	return nil
}

func validateSessionID(id session.ID) error {
	name := string(id)
	if name == "" {
		return fmt.Errorf("session ID is empty")
	}
	for _, character := range name {
		if character >= 'a' && character <= 'z' ||
			character >= 'A' && character <= 'Z' ||
			character >= '0' && character <= '9' ||
			character == '-' {
			continue
		}
		return fmt.Errorf("session ID %q must contain only ASCII letters, digits, and dashes", id)
	}
	return nil
}
