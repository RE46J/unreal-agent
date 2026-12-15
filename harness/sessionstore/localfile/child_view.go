package localfile

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"unsafe"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// ChildViewCursor indexes the committed records of one child log. It keeps no
// history bodies or Operation state. Its zero value is ready to use; the
// caller serializes reads and owns the cursor's lifetime.
type ChildViewCursor struct {
	log        appendCursor
	checked    os.FileInfo
	header     session.Session
	history    historyHead
	inherited  sessionstore.Sequence
	items      []childRecordPosition
	operations map[operation.ID]childOperationPosition
	unfinished map[operation.ID]struct{}
	lastRead   int64
}

type childRecordPosition struct{ offset, size int64 }
type childOperationPosition struct {
	childRecordPosition
	typ     operation.Type
	version operation.Version
	item    bool
}

func (c *ChildViewCursor) LastReadBytes() int64 { return c.lastRead }

// Revision advances with the committed file prefix, including records that do
// not advance the history sequence. It says nothing about runtime liveness.
func (c *ChildViewCursor) Revision() uint64 { return uint64(c.log.offset) }

// EstimatedRetainedBytes excludes map overhead and referenced strings.
func (c *ChildViewCursor) EstimatedRetainedBytes() int64 {
	h := &c.history
	const id = int64(unsafe.Sizeof(""))
	return int64(cap(c.items))*int64(unsafe.Sizeof(childRecordPosition{})) +
		int64(len(c.unfinished)+len(c.operations)+len(h.turns)+len(h.ownedTurns)+len(h.respondedTurns))*id +
		int64(len(c.operations))*int64(unsafe.Sizeof(childOperationPosition{})) +
		int64(len(h.toolCallStatuses))*int64(unsafe.Sizeof(toolCallStatusKey{}))
}

// ReadChildView observes only new committed records after the initial index.
// A replaced or truncated log starts a new projection with reset. Item and
// Operation values go to observers in canonical record order; callers should
// keep only what is needed for display.
func (s *Store) ReadChildView(ctx context.Context, id session.ID, c *ChildViewCursor, reset func(session.Session), item func(sessionstore.Item), op func(operation.Operation)) error {
	var read int64
	defer func() { c.lastRead = read }()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	f, err := s.OpenRecord(id)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	cursor := c.log
	if c.header.ID != id {
		cursor = appendCursor{}
	} else if old := c.checked; old != nil && os.SameFile(old, info) && old.Size() == info.Size() && old.ModTime().Equal(info.ModTime()) {
		return nil
	}
	next, err := readCommittedFile(ctx, id, f, info, cursor, nil, func(h session.Session, log io.Reader) error {
		inherited, err := analysisForkBoundary(ctx, countedLogReader{Reader: log, bytesRead: &read})
		if err != nil {
			return err
		}
		*c = ChildViewCursor{header: h, history: newHistoryHead(), inherited: inherited, operations: make(map[operation.ID]childOperationPosition), unfinished: make(map[operation.ID]struct{})}
		reset(h)
		return nil
	}, func(line []byte, offset int64) error {
		if err := c.record(line, childRecordPosition{offset, int64(len(line))}, item, op); err != nil {
			return fmt.Errorf("child %q record at byte %d: %w", id, offset, err)
		}
		return nil
	}, &read)
	c.log, c.checked = next, nil
	if err == nil {
		c.checked = info
	}
	return err
}

func (c *ChildViewCursor) record(line []byte, pos childRecordPosition, visitItem func(sessionstore.Item), visitOp func(operation.Operation)) error {
	if r, ok := decodeResponseItem(line); ok {
		return c.item(r, pos, visitItem, visitOp)
	}
	kind, data, err := decodeRecord(line)
	if err != nil {
		return err
	}
	switch kind {
	case recordItem:
		r, err := decodeAnalysisItem(data)
		if err != nil {
			return err
		}
		return c.item(r, pos, visitItem, visitOp)
	case recordOperation:
		if c.history.itemSequence < c.inherited {
			return fmt.Errorf("operation record appears in inherited history")
		}
		var r operationRecord
		if err := json.Unmarshal(data, &r); err != nil {
			return err
		}
		v := r.Operation
		if err := validateOperation(v); err != nil {
			return err
		}
		old, ok := c.operations[v.ID]
		if !ok || old.typ != v.Type || old.version != v.Version {
			return fmt.Errorf("operation checkpoint has no matching initialization: %q", v.ID)
		}
		old.childRecordPosition, old.item = pos, false
		c.setOperation(v, old)
		visitOp(v)
		return nil
	default:
		return fmt.Errorf("unexpected record type %q", kind)
	}
}

func (c *ChildViewCursor) item(r itemRecord, pos childRecordPosition, visitItem func(sessionstore.Item), visitOp func(operation.Operation)) error {
	item := r.Item
	if err := validateItemRecord(r, c.history.itemSequence+1); err != nil {
		return err
	}
	var initialized []operation.Operation
	if item.Sequence <= c.inherited {
		if len(r.Operations) != 0 {
			return fmt.Errorf("inherited item %d initializes operations", item.Sequence-1)
		}
		item = c.history.inheritItem(item)
	} else {
		switch value := item.Data.(type) {
		case inbox.Input:
			v, err := inputOperation(value)
			if err != nil {
				return err
			}
			if v.ID != "" {
				if _, ok := c.operations[v.ID]; ok {
					return fmt.Errorf("operation intent ID already exists")
				}
				initialized = []operation.Operation{v}
			}
		case session.Turn:
			if err := c.history.acceptTurn(c.header.ID, value); err != nil {
				return err
			}
		case sessionstore.ModelResponse:
			if err := c.history.acceptResponse(c.header.ID, value.TurnID); err != nil {
				return err
			}
		case sessionstore.ToolCallStatus:
			initialize, err := c.history.acceptToolCallStatus(c.header.ID, value, r.Operations, func(id operation.ID) bool {
				_, ok := c.operations[id]
				return ok
			})
			if err != nil {
				return err
			}
			if initialize {
				initialized = r.Operations
			}
			item = analysisItem(r, false)
		case sessionstore.Fork:
			return fmt.Errorf("fork requires inherited history replay")
		}
	}
	c.history.itemSequence = item.Sequence
	c.items = append(c.items, pos)
	visitItem(item)
	for _, v := range initialized {
		c.setOperation(v, childOperationPosition{pos, v.Type, v.Version, true})
		visitOp(v)
	}
	return nil
}

func (c *ChildViewCursor) setOperation(v operation.Operation, pos childOperationPosition) {
	c.operations[v.ID] = pos
	if terminalOperationStatus(v.Status) {
		delete(c.unfinished, v.ID)
	} else {
		c.unfinished[v.ID] = struct{}{}
	}
}

// ChildViewPage decodes only the indexed page and, when requested, its
// referenced Operations and the unfinished Operations. It reads the same
// inode and committed prefix as the cursor or errors.
func (s *Store) ChildViewPage(ctx context.Context, id session.ID, c *ChildViewCursor, after sessionstore.Sequence, limit int, operations bool) (sessionstore.Page, []operation.Operation, error) {
	c.lastRead = 0
	if err := context.Cause(ctx); err != nil {
		return sessionstore.Page{}, nil, err
	}
	if c.header.ID != id || c.log.offset == 0 {
		return sessionstore.Page{}, nil, fs.ErrNotExist
	}
	start := int(min(uint64(after), uint64(len(c.items))))
	end := start + min(limit, len(c.items)-start)
	page := sessionstore.Page{NextAfter: after, More: end < len(c.items)}
	if start == end && (!operations || len(c.unfinished) == 0) {
		return page, nil, nil
	}
	f, err := s.openChildViewPrefix(id, c)
	if err != nil {
		return sessionstore.Page{}, nil, err
	}
	defer f.Close()
	var selected map[operation.ID]struct{}
	var records map[childRecordPosition]itemRecord
	if operations {
		selected = make(map[operation.ID]struct{}, len(c.unfinished))
		for oid := range c.unfinished {
			selected[oid] = struct{}{}
		}
		records = make(map[childRecordPosition]itemRecord)
	}
	for i := start; i < end; i++ {
		line, err := c.readRecord(ctx, f, c.items[i])
		if err != nil {
			return sessionstore.Page{}, nil, err
		}
		r, err := analysisItemRecord(line)
		if err != nil {
			return sessionstore.Page{}, nil, err
		}
		if err := validateItemRecord(r, sessionstore.Sequence(i+1)); err != nil {
			return sessionstore.Page{}, nil, err
		}
		item := analysisItem(r, r.Item.Sequence <= c.inherited)
		page.Items = append(page.Items, item)
		page.NextAfter = item.Sequence
		if operations && item.Sequence > c.inherited {
			sessionstore.VisitOperationReferences(item, func(oid operation.ID) {
				if loc, ok := c.operations[oid]; ok {
					selected[oid] = struct{}{}
					if loc.childRecordPosition == c.items[i] {
						records[loc.childRecordPosition] = r
					}
				}
			})
		}
	}
	if len(selected) == 0 {
		return page, nil, nil
	}
	ops := make([]operation.Operation, 0, len(selected))
	// Several initializations can share a tool status record. Order seeks by
	// position; reuse an already decoded page record or the previous seek.
	ids := make([]operation.ID, 0, len(selected))
	for oid := range selected {
		ids = append(ids, oid)
	}
	slices.SortFunc(ids, func(a, b operation.ID) int {
		if n := cmp.Compare(c.operations[a].offset, c.operations[b].offset); n != 0 {
			return n
		}
		return cmp.Compare(a, b)
	})
	var previous childRecordPosition
	var values []operation.Operation
	for _, oid := range ids {
		loc := c.operations[oid]
		if loc.childRecordPosition != previous {
			if r, ok := records[loc.childRecordPosition]; ok {
				values, err = childItemOperations(r)
			} else {
				values, err = c.operationsAt(ctx, f, loc)
			}
			if err != nil {
				return sessionstore.Page{}, nil, err
			}
			previous = loc.childRecordPosition
		}
		v, err := childOperationValue(id, oid, values)
		if err != nil {
			return sessionstore.Page{}, nil, err
		}
		ops = append(ops, v)
	}
	return page, ops, nil
}

// ChildViewOperation reads the latest committed value at one indexed ID.
func (s *Store) ChildViewOperation(ctx context.Context, id session.ID, c *ChildViewCursor, oid operation.ID) (operation.Operation, error) {
	c.lastRead = 0
	if err := context.Cause(ctx); err != nil {
		return operation.Operation{}, err
	}
	loc, ok := c.operations[oid]
	if c.header.ID != id || !ok {
		return operation.Operation{}, fs.ErrNotExist
	}
	f, err := s.openChildViewPrefix(id, c)
	if err != nil {
		return operation.Operation{}, err
	}
	defer f.Close()
	values, err := c.operationsAt(ctx, f, loc)
	if err != nil {
		return operation.Operation{}, err
	}
	return childOperationValue(id, oid, values)
}

// ErrChildViewConverted means the archive switched formats after indexing.
// Recheck the new record and its lineage before using any positions.
var ErrChildViewConverted = fmt.Errorf("child archive format changed")

func (s *Store) openChildViewPrefix(id session.ID, c *ChildViewCursor) (RecordFile, error) {
	f, err := s.OpenRecord(id)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !c.log.matches(info) {
		if c.log.file != nil && isGzip(c.log.file) != isGzip(info) {
			err = ErrChildViewConverted
		} else {
			err = fmt.Errorf("child %q record prefix changed", id)
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (c *ChildViewCursor) readRecord(ctx context.Context, f RecordFile, pos childRecordPosition) ([]byte, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return readChildRecord(f, pos, &c.lastRead)
}

func (c *ChildViewCursor) operationsAt(ctx context.Context, f RecordFile, pos childOperationPosition) ([]operation.Operation, error) {
	line, err := c.readRecord(ctx, f, pos.childRecordPosition)
	if err != nil {
		return nil, err
	}
	return childRecordOperations(line, pos.item)
}

func childOperationValue(id session.ID, oid operation.ID, values []operation.Operation) (operation.Operation, error) {
	for _, value := range values {
		if value.ID == oid {
			return value, nil
		}
	}
	return operation.Operation{}, fmt.Errorf("child %q operation position changed for %q", id, oid)
}

func readChildRecord(f RecordFile, pos childRecordPosition, read *int64) ([]byte, error) {
	line := make([]byte, pos.size)
	n, err := f.ReadAt(line, pos.offset)
	*read += int64(n)
	return line, err
}

func childRecordOperations(line []byte, item bool) ([]operation.Operation, error) {
	if item {
		r, err := analysisItemRecord(line)
		if err != nil {
			return nil, err
		}
		return childItemOperations(r)
	}
	kind, data, err := decodeRecord(line)
	if err != nil {
		return nil, err
	}
	if kind != recordOperation {
		return nil, fmt.Errorf("expected operation record, got %q", kind)
	}
	var r operationRecord
	err = json.Unmarshal(data, &r)
	return []operation.Operation{r.Operation}, err
}

func childItemOperations(r itemRecord) ([]operation.Operation, error) {
	if input, ok := r.Item.Data.(inbox.Input); ok {
		v, err := inputOperation(input)
		return []operation.Operation{v}, err
	}
	return r.Operations, nil
}
