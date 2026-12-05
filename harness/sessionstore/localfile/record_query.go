package localfile

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// RecordQueryView holds a fixed committed prefix on one canonical inode. Only
// positions and identity metadata survive indexing; payloads are read on demand.
// It does not borrow the writer's state and works for archived Sessions.
// Call Close when done. Do not use the view concurrently with Close.
type RecordQueryView struct {
	ID             session.ID
	file           *os.File
	size           int64
	inherited      sessionstore.Sequence
	items          []recordQueryItem
	configurations []sessionstore.Sequence
	operations     []recordQueryOperation
	positions      map[operation.ID]int
	checkpoints    []recordQueryCheckpoint
}

type recordQuerySpan struct{ offset, size int64 }

// Operation members share a record with other payloads. Keep their exact
// subranges so a later read never decodes sibling operations from a receipt.
func (s *recordQuerySpan) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	data, err := dec.ReadValue()
	if err == nil {
		s.size = int64(len(data))
		s.offset = dec.InputOffset() - s.size
	}
	return err
}

func (s recordQuerySpan) value(line []byte) []byte {
	return line[s.offset : s.offset+s.size]
}

func (s recordQuerySpan) reader(f *os.File) *io.SectionReader {
	return io.NewSectionReader(f, s.offset, s.size)
}

type recordQueryItem struct {
	recordQuerySpan
	at          time.Time
	checkAccess bool
}

type recordQueryOperation struct {
	id      operation.ID
	typ     operation.Type
	version operation.Version
	status  operation.Status
	span    recordQuerySpan
	intent  sessionstore.Sequence // nonzero for an initializing input
	at      time.Time
}

type recordQueryCheckpoint struct {
	recordQuerySpan
	position int
	at       time.Time
}

func (s *Store) OpenRecordQuery(ctx context.Context, id session.ID) (*RecordQueryView, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	f, err := s.OpenRecord(id)
	if err != nil {
		return nil, err
	}
	view, err := indexRecordQuery(ctx, id, f)
	if err != nil {
		f.Close()
	}
	return view, err
}

func (v *RecordQueryView) Close() error { return v.file.Close() }

func indexRecordQuery(ctx context.Context, id session.ID, f *os.File) (*RecordQueryView, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	v := &RecordQueryView{ID: id, file: f, positions: make(map[operation.ID]int)}
	head := newHistoryHead()
	prefix, err := readCommittedFile(ctx, id, f, info, appendCursor{}, nil,
		func(_ session.Session, log io.Reader) error {
			var err error
			v.inherited, err = analysisForkBoundary(ctx, log)
			return err
		}, func(line []byte, offset int64) error {
			if err := v.indexRecord(&head, line, offset); err != nil {
				return fmt.Errorf("Session %q record at byte %d: %w", id, offset, err)
			}
			return nil
		}, nil)
	if err != nil {
		return nil, err
	}
	v.size = prefix.offset
	return v, nil
}

// RawItem returns the canonical line and whether its Host payload must be
// decoded for the caller's instruction-source permission check.
func (v *RecordQueryView) RawItem(seq sessionstore.Sequence) (*io.SectionReader, bool, error) {
	if seq == 0 || seq > sessionstore.Sequence(len(v.items)) {
		return nil, false, fs.ErrNotExist
	}
	i := v.items[seq-1]
	return i.reader(v.file), i.checkAccess, nil
}

// Item returns one typed item and its exact canonical line (including LF).
func (v *RecordQueryView) Item(seq sessionstore.Sequence) (sessionstore.Item, []byte, error) {
	line, _, err := v.RawItem(seq)
	if err != nil {
		return sessionstore.Item{}, nil, err
	}
	return v.readItem(seq, line)
}

func (v *RecordQueryView) readItem(seq sessionstore.Sequence, line *io.SectionReader) (sessionstore.Item, []byte, error) {
	data, err := readRecordSection(line)
	if err != nil {
		return sessionstore.Item{}, nil, err
	}
	item, err := decodeIndexedItem(data[:len(data)-1], seq, v.inherited)
	return item, data, err
}

// WalkConfigurations visits configuration values in item order, including
// inherited records. Bytes are only valid for the duration of the callback.
func (v *RecordQueryView) WalkConfigurations(ctx context.Context, visit func(jsontext.Value)) error {
	for _, seq := range v.configurations {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		item, _, err := v.Item(seq)
		if err != nil {
			return err
		}
		visit(item.Data.(sessionstore.HostRecord).Configuration)
	}
	return nil
}

// WalkItems decodes one item at a time, after applying the timestamp bounds.
func (v *RecordQueryView) WalkItems(ctx context.Context, selectItem func(time.Time) bool, visit func(sessionstore.Item, []byte) error) error {
	for n, i := range v.items {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if !selectItem(i.at) {
			continue
		}
		item, data, err := v.readItem(sessionstore.Sequence(n+1), i.reader(v.file))
		if err != nil {
			return err
		}
		if err := visit(item, data); err != nil {
			return err
		}
	}
	return nil
}

// WalkOperations visits latest values in initial-operation order. The metadata
// predicate avoids fetching Operation payloads that cannot contribute evidence.
func (v *RecordQueryView) WalkOperations(ctx context.Context, selectOp func(operation.ID, operation.Type, operation.Status, time.Time) bool,
	visit func(operation.Operation, time.Time) error,
) error {
	for _, op := range v.operations {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if !selectOp(op.id, op.typ, op.status, op.at) {
			continue
		}
		value, err := v.readOperation(op)
		if err != nil {
			return err
		}
		if err := visit(value, op.at); err != nil {
			return err
		}
	}
	return nil
}

func (v *RecordQueryView) Operation(id operation.ID) (operation.Operation, error) {
	pos, ok := v.positions[id]
	if !ok {
		return operation.Operation{}, fs.ErrNotExist
	}
	return v.readOperation(v.operations[pos])
}

func (v *RecordQueryView) readOperation(op recordQueryOperation) (operation.Operation, error) {
	if op.intent != 0 {
		item, _, err := v.Item(op.intent)
		if err != nil {
			return operation.Operation{}, err
		}
		return sessionstore.DecodeOperationIntent(item.Data.(inbox.Input))
	}
	data, err := readRecordSection(op.span.reader(v.file))
	if err != nil {
		return operation.Operation{}, err
	}
	var value operation.Operation
	if err := json.Unmarshal(data, &value); err != nil {
		return operation.Operation{}, err
	}
	return value, validateOperation(value)
}

func (v *RecordQueryView) RawOperation(id operation.ID, offset int64) (*io.SectionReader, error) {
	i, ok := slices.BinarySearchFunc(v.checkpoints, offset, func(c recordQueryCheckpoint, offset int64) int {
		return cmp.Compare(c.offset, offset)
	})
	if ok {
		if v.operations[v.checkpoints[i].position].id != id {
			return nil, fs.ErrNotExist
		}
		return v.checkpoints[i].reader(v.file), nil
	}
	var previous [1]byte
	if offset >= 0 && offset < v.size {
		if offset == 0 {
			return nil, fs.ErrNotExist
		}
		if _, err := v.file.ReadAt(previous[:], offset-1); err != nil {
			return nil, err
		}
		if previous[0] == '\n' {
			return nil, fs.ErrNotExist
		}
	}
	return nil, fmt.Errorf("offset is outside the committed record boundaries")
}

// WalkCheckpoints visits raw checkpoints in canonical byte order. Latest
// operation attribution can be resolved separately using the same prefix.
func (v *RecordQueryView) WalkCheckpoints(ctx context.Context, visit func(record.Address, operation.Type, time.Time, *io.SectionReader) error) error {
	for _, c := range v.checkpoints {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		op := v.operations[c.position]
		a := record.Address{Kind: record.OperationCheckpoint, Session: string(v.ID), Operation: string(op.id), Offset: c.offset}
		if err := visit(a, op.typ, c.at, c.reader(v.file)); err != nil {
			return err
		}
	}
	return nil
}

func readRecordSection(r *io.SectionReader) ([]byte, error) {
	data := make([]byte, r.Size())
	_, err := io.ReadFull(r, data)
	return data, err
}
