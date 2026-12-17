package localfile

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"io/fs"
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
	ID        session.ID
	file      RecordFile
	positions map[operation.ID]int
	index     recordQueryIndex
}

// Only these identity fields and spans go into the sidecar. The operation
// position map is reconstructed in initial-operation order when needed.
type recordQueryIndex struct {
	Size           int64
	Inherited      sessionstore.Sequence
	Items          []recordQueryItem
	Configurations []sessionstore.Sequence
	Operations     []recordQueryOperation
	Checkpoints    []recordQueryCheckpoint
	ConfigHandle   operation.ID
	ConfigParent   session.ID
}

type recordQuerySpan struct{ Offset, Size int64 }

// Operation members share a record with other payloads. Keep their exact
// subranges so a later read never decodes sibling operations from a receipt.
func (s *recordQuerySpan) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	data, err := dec.ReadValue()
	if err == nil {
		s.Size = int64(len(data))
		s.Offset = dec.InputOffset() - s.Size
	}
	return err
}

func (s recordQuerySpan) value(line []byte) []byte {
	return line[s.Offset : s.Offset+s.Size]
}

func (s recordQuerySpan) reader(f io.ReaderAt) *io.SectionReader {
	return io.NewSectionReader(f, s.Offset, s.Size)
}

type recordQueryItem struct {
	Span        recordQuerySpan
	At          time.Time
	CheckAccess bool
	Kinds       recordKinds
	Handles     []operation.ID // empty means use the containing Session's handle
}

type recordQueryOperation struct {
	ID      operation.ID
	Type    operation.Type
	Version operation.Version
	Status  operation.Status
	Span    recordQuerySpan
	Intent  sessionstore.Sequence // nonzero for an initializing input
	At      time.Time
	Handle  operation.ID
	Start   bool
}

type recordQueryCheckpoint struct {
	Span     recordQuerySpan
	Position int
	At       time.Time
}

func (s *Store) OpenRecordQuery(ctx context.Context, id session.ID) (*RecordQueryView, error) {
	view, _, err := s.SelectRecordQuery(ctx, id, true, record.Query{}, "")
	return view, err
}

func (v *RecordQueryView) Close() error { return v.file.Close() }

// RawItem returns the canonical line and whether its Host payload must be
// decoded for the caller's instruction-source permission check.
func (v *RecordQueryView) RawItem(seq sessionstore.Sequence) (*io.SectionReader, bool, error) {
	if seq == 0 || seq > sessionstore.Sequence(len(v.index.Items)) {
		return nil, false, fs.ErrNotExist
	}
	i := v.index.Items[seq-1]
	return i.Span.reader(v.file), i.CheckAccess, nil
}

// Item returns one typed item and its exact canonical line (including LF).
func (v *RecordQueryView) Item(seq sessionstore.Sequence) (sessionstore.Item, []byte, error) {
	line, _, err := v.RawItem(seq)
	if err != nil {
		return sessionstore.Item{}, nil, err
	}
	data, err := readRecordSection(line)
	if err != nil {
		return sessionstore.Item{}, nil, err
	}
	item, err := decodeIndexedItem(data[:len(data)-1], seq, v.index.Inherited)
	return item, data, err
}

// WalkConfigurations visits configuration values in item order, including
// inherited records. Bytes are only valid for the duration of the callback.
func (v *RecordQueryView) WalkConfigurations(ctx context.Context, visit func(jsontext.Value)) error {
	for _, seq := range v.index.Configurations {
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
	return v.walkItems(ctx, record.Query{}, func(i recordQueryItem) bool { return selectItem(i.At) }, visit)
}

// WalkMatchingItems discards impossible candidates using the index and, for
// plain text, the canonical bytes. The caller still verifies every match and
// its permissions against the decoded item.
func (v *RecordQueryView) WalkMatchingItems(ctx context.Context, q record.Query, handle operation.ID, visit func(sessionstore.Item, []byte) error) error {
	return v.walkItems(ctx, q, func(i recordQueryItem) bool { return i.matches(q, handle) }, visit)
}

func (v *RecordQueryView) walkItems(ctx context.Context, q record.Query, selectItem func(recordQueryItem) bool, visit func(sessionstore.Item, []byte) error) error {
	// Only a rejected candidate may reuse its read buffer. The callback
	// owns every byte slice we publish, including across subsequent reads.
	var scratch []byte
	needle := []byte(q.Text)
	for n, i := range v.index.Items {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if !selectItem(i) {
			continue
		}
		if int64(cap(scratch)) < i.Span.Size {
			scratch = make([]byte, i.Span.Size)
		}
		data := scratch[:i.Span.Size]
		if _, err := io.ReadFull(i.Span.reader(v.file), data); err != nil {
			return err
		}
		if !i.mayContain(q.Kind, data, needle) {
			continue
		}
		scratch = nil
		item, err := decodeIndexedItem(data[:len(data)-1], sessionstore.Sequence(n+1), v.index.Inherited)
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
	for _, op := range v.index.Operations {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if !selectOp(op.ID, op.Type, op.Status, op.At) {
			continue
		}
		value, err := v.readOperation(op)
		if err != nil {
			return err
		}
		if err := visit(value, op.At); err != nil {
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
	return v.readOperation(v.index.Operations[pos])
}

func (v *RecordQueryView) readOperation(op recordQueryOperation) (operation.Operation, error) {
	if op.Intent != 0 {
		item, _, err := v.Item(op.Intent)
		if err != nil {
			return operation.Operation{}, err
		}
		return sessionstore.DecodeOperationIntent(item.Data.(inbox.Input))
	}
	data, err := readRecordSection(op.Span.reader(v.file))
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
	i, ok := slices.BinarySearchFunc(v.index.Checkpoints, offset, func(c recordQueryCheckpoint, offset int64) int {
		return cmp.Compare(c.Span.Offset, offset)
	})
	if ok {
		if v.index.Operations[v.index.Checkpoints[i].Position].ID != id {
			return nil, fs.ErrNotExist
		}
		return v.index.Checkpoints[i].Span.reader(v.file), nil
	}
	var previous [1]byte
	if offset >= 0 && offset < v.index.Size {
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
	for _, c := range v.index.Checkpoints {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		op := v.index.Operations[c.Position]
		a := record.Address{Kind: record.OperationCheckpoint, Session: string(v.ID), Operation: string(op.ID), Offset: c.Span.Offset}
		if err := visit(a, op.Type, c.At, c.Span.reader(v.file)); err != nil {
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
