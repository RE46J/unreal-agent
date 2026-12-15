package localfile

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"unsafe"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// AnalysisCursor holds the last processed prefix of one Session log. Its zero
// value is ready to use. Do not copy it after use or read it concurrently.
type AnalysisCursor struct {
	log           appendCursor
	id            session.ID
	inherited     sessionstore.Sequence
	history       historyHead
	projection    analysisProjection
	facts         sessionstore.ContextFacts
	lastReadBytes int64
	// sealed marks a cursor that ResumeArchivedAnalysis placed at the end of
	// an archived record without reading it. It has no replay state to
	// continue from, so any change rereads the record from its header.
	sealed bool
}

// ContextFacts returns the cursor's valid prefix, or nil before a header has
// been accepted. The result is read-only and valid until the next ReadAnalysis.
func (c *AnalysisCursor) ContextFacts() *sessionstore.ContextFacts {
	if c.id == "" {
		return nil
	}
	return &c.facts
}

// LastReadBytes is the log I/O from the most recent ReadAnalysis or
// ReadAnalysisItem call. Buffered lookahead and partial reads count.
func (c *AnalysisCursor) LastReadBytes() int64 { return c.lastReadBytes }

// EstimatedRetainedBytes counts immediate dynamic storage for the major
// cursor indexes. The caller includes the inline AnalysisCursor itself.
// Nested strings, maps/slices and runtime map overhead are not counted.
func (c *AnalysisCursor) EstimatedRetainedBytes() int64 {
	h, p := &c.history, &c.projection
	const idBytes = int64(unsafe.Sizeof(""))
	return int64(cap(c.facts.Rows))*int64(unsafe.Sizeof(sessionstore.ContextFactCounts{})) +
		int64(len(h.turns)+len(h.ownedTurns)+len(h.respondedTurns))*idBytes +
		int64(len(h.toolCallStatuses))*int64(unsafe.Sizeof(toolCallStatusKey{})) +
		int64(len(p.operations))*int64(unsafe.Sizeof(operation.ID(""))+unsafe.Sizeof(analysisOperation{})) +
		int64(len(p.applied)+len(p.settled)+len(p.questions))*idBytes +
		int64(len(p.approvals))*2*idBytes +
		int64(len(p.children))*(idBytes+int64(unsafe.Sizeof(analysisChild{}))) +
		int64(len(p.waiting))*(idBytes+int64(unsafe.Sizeof(analysisWait{})))
}

// ReadAnalysis streams committed records without acquiring a writer lease.
// A valid header triggers reset on the first read or after replacement or
// truncation. The item callback receives the record's starting byte offset,
// followed by the operation initializations in that item, if any. The
// operation callback also receives each standalone checkpoint in byte order;
// inherited and duplicate receipts do not initialize operations. Callbacks may
// be nil.
//
// Open or header errors leave the previous prefix alone. After a valid header,
// a record error or cancellation leaves callbacks and cursor at the last
// successfully processed record; the next call resumes there.
func (s *Store) ReadAnalysis(ctx context.Context, id session.ID, c *AnalysisCursor, reset func(session.Session),
	visitItem func(sessionstore.Item, int64), visitOperation func(operation.Operation),
) error {
	var readBytes int64
	defer func() { c.lastReadBytes = readBytes }()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	sameID := c.id == id
	cursor := c.log
	if !sameID {
		cursor = appendCursor{}
	}
	sealed := c.sealed && sameID
	if sealed {
		info, err := s.statRecord(id, c.log.archived)
		if err != nil {
			return err
		}
		if c.log.matches(info) && info.Size() == c.log.file.Size() {
			return nil
		}
		cursor = appendCursor{}
	}
	changed, started := false, false
	next, err := s.readCommitted(ctx, id, cursor, func() { changed = true }, func(header session.Session, log io.Reader) error {
		inherited, err := analysisForkBoundary(ctx, countedLogReader{Reader: log, bytesRead: &readBytes})
		if err != nil {
			return err
		}
		*c = AnalysisCursor{id: id, inherited: inherited, history: newHistoryHead()}
		started = true
		if reset != nil {
			reset(header)
		}
		return nil
	}, func(line []byte, offset int64) error {
		if err := c.readRecord(line, offset, visitItem, visitOperation); err != nil {
			return fmt.Errorf("Session %q analysis record at byte %d: %w", id, offset, err)
		}
		return nil
	}, &readBytes)
	if started {
		c.log = next
	} else if sealed {
		// Keep the sealed position: the next call compares the record again.
	} else if sameID && !changed {
		c.log = next
	} else if sameID {
		// Do not resume the old byte offset if the changed inode is repaired
		// before the next call. Its valid projection remains visible until reset.
		c.log = appendCursor{}
	}
	return err
}

// Fork publication atomically writes an inherited prefix through its final
// fork marker. Locate that marker before observing records; only this initial
// read needs lookahead. Canonical layout skips payloads without decoding them;
// a standalone checkpoint cannot precede a fork in a valid log.
func analysisForkBoundary(ctx context.Context, log io.Reader) (sessionstore.Sequence, error) {
	const prefix = `{"type":"item","data":{"Item":{"Sequence":`
	const opPrefix = `{"type":"operation","data":`
	input := bufio.NewReaderSize(log, 128<<10)
	var sequence, inherited sessionstore.Sequence
	for {
		line, err := input.ReadSlice('\n')
		if errors.Is(err, io.EOF) {
			return inherited, nil
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return 0, err
		}
		if err := context.Cause(ctx); err != nil {
			return 0, err
		}
		var kind recordType
		var fork bool
		fast := false
		switch {
		case bytes.HasPrefix(line, []byte(prefix)):
			// Kind follows the sequence and timestamp, ahead of Data.
			_, tail, _ := bytes.Cut(line[:min(len(line), 180)], []byte(`,"Kind":`))
			if k, _, ok := bytes.Cut(tail, []byte(`,"Data":`)); ok && len(k) >= 2 && k[0] == '"' && k[len(k)-1] == '"' &&
				!bytes.ContainsAny(k[1:len(k)-1], "\\\"") {
				kind, fork, fast = recordItem, bytes.Equal(k, []byte(`"fork"`)), true
			}
		case bytes.HasPrefix(line, []byte(opPrefix)):
			// Even when this checkpoint is torn, no committed record can
			// follow it. Do not read a potentially large checkpoint body.
			return inherited, nil
		}
		if !fast && errors.Is(err, bufio.ErrBufferFull) {
			line = bytes.Clone(line)
		}
		for errors.Is(err, bufio.ErrBufferFull) {
			var part []byte
			part, err = input.ReadSlice('\n')
			if !fast {
				line = append(line, part...)
			}
		}
		if errors.Is(err, io.EOF) {
			return inherited, nil
		}
		if err != nil {
			return 0, err
		}
		if !fast {
			var envelope struct {
				Type recordType `json:"type"`
				Data struct {
					Item struct{ Kind sessionstore.ItemKind }
				} `json:"data"`
			}
			// The ordinary record decoder diagnoses invalid lines. Continue
			// looking for a fork so that preceding valid items replay correctly.
			if json.Unmarshal(line, &envelope) == nil {
				kind, fork = envelope.Type, envelope.Data.Item.Kind == sessionstore.ItemFork
			}
		}
		if kind == recordOperation {
			return inherited, nil
		}
		if kind == recordItem {
			sequence++
			if fork {
				inherited = sequence
			}
		}
	}
}

// ReadAnalysisItem rereads the item at an offset reported by ReadAnalysis.
// The offset belongs to the cursor's current prefix and must not be reused
// after reset. Only that record is decoded; this does not advance the cursor.
func (s *Store) ReadAnalysisItem(ctx context.Context, id session.ID, c *AnalysisCursor, offset int64) (sessionstore.Item, error) {
	c.lastReadBytes = 0
	if err := context.Cause(ctx); err != nil {
		return sessionstore.Item{}, err
	}
	if id != c.id || c.sealed || offset <= 0 || offset >= c.log.offset {
		return sessionstore.Item{}, fs.ErrNotExist
	}
	f, err := s.OpenRecord(id)
	if err != nil {
		return sessionstore.Item{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return sessionstore.Item{}, err
	}
	if !c.log.matches(info) {
		return sessionstore.Item{}, fmt.Errorf("Session %q analysis prefix changed", id)
	}
	for line, err := range committedLines(countedLogReader{Reader: io.NewSectionReader(f, offset, c.log.offset-offset), bytesRead: &c.lastReadBytes}) {
		if err != nil {
			return sessionstore.Item{}, err
		}
		if err := context.Cause(ctx); err != nil {
			return sessionstore.Item{}, err
		}
		r, err := analysisItemRecord(line)
		if err != nil {
			return sessionstore.Item{}, fmt.Errorf("Session %q analysis item at byte %d: %w", id, offset, err)
		}
		return analysisItem(r, r.Item.Sequence <= c.inherited), nil
	}
	return sessionstore.Item{}, fs.ErrNotExist
}

func analysisItemRecord(line []byte) (itemRecord, error) {
	if r, ok := decodeResponseItem(line); ok {
		return r, nil
	}
	kind, data, err := decodeRecord(line)
	if err != nil {
		return itemRecord{}, err
	}
	if kind != recordItem {
		return itemRecord{}, fmt.Errorf("expected item record, got %q", kind)
	}
	return decodeAnalysisItem(data)
}

func decodeAnalysisItem(data []byte) (itemRecord, error) {
	var r itemRecord
	if err := json.Unmarshal(data, &r); err != nil {
		return itemRecord{}, fmt.Errorf("decode item record: %w", err)
	}
	return r, nil
}

func analysisItem(r itemRecord, inherited bool) sessionstore.Item {
	item := r.Item
	if status, ok := item.Data.(sessionstore.ToolCallStatus); ok {
		status.Operations = r.Operations
		if inherited {
			status.Operations = nil
		}
		item.Data = status
	}
	return item
}

// analysisResponseUsage keeps only the members of a model response's raw
// provider usage that the analysis reads: whether it is present or null, and
// the reported input/output counters and input token details. Other members,
// such as a large attribution payload, are validated by the same decoder but
// not copied. Export rereads the canonical item with ReadAnalysisItem.
var analysisResponseUsage = json.WithUnmarshalers(json.UnmarshalFromFunc(func(dec *jsontext.Decoder, raw *jsontext.Value) error {
	if dec.PeekKind() != '{' || dec.StackPointer() != "/data/Item/Data/Response/Usage/Raw" {
		return errors.ErrUnsupported
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	kept := append((*raw)[:0], '{')
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return err
		}
		switch member := name.String(); member {
		case "input_tokens", "output_tokens", "input_tokens_details":
			value, err := dec.ReadValue()
			if err != nil {
				return err
			}
			if len(kept) > 1 {
				kept = append(kept, ',')
			}
			kept = append(append(append(append(kept, '"'), member...), `":`...), value...)
		default:
			if err := dec.SkipValue(); err != nil {
				return err
			}
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	*raw = append(kept, '}')
	return nil
}))

func (c *AnalysisCursor) readRecord(line []byte, offset int64, visitItem func(sessionstore.Item, int64), visitOperation func(operation.Operation)) error {
	if r, ok := decodeResponseItem(line, analysisResponseUsage); ok {
		return c.readItem(r, offset, visitItem, visitOperation)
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
		return c.readItem(r, offset, visitItem, visitOperation)
	case recordOperation:
		if c.history.itemSequence < c.inherited {
			return fmt.Errorf("operation record appears in inherited history")
		}
		var r operationRecord
		if err := json.Unmarshal(data, &r); err != nil {
			return fmt.Errorf("decode operation record: %w", err)
		}
		if err := c.readOperation(r, offset); err != nil {
			return err
		}
		if visitOperation != nil {
			visitOperation(r.Operation)
		}
		return nil
	case recordSession:
		return fmt.Errorf("session record must be first")
	default:
		return fmt.Errorf("unsupported record type %q", kind)
	}
}

func (c *AnalysisCursor) readItem(r itemRecord, offset int64, visitItem func(sessionstore.Item, int64), visitOperation func(operation.Operation)) error {
	item := r.Item
	if err := validateItemRecord(r, c.history.itemSequence+1); err != nil {
		return err
	}
	if item.Sequence <= c.inherited {
		if len(r.Operations) != 0 {
			return fmt.Errorf("inherited item %d initializes operations", item.Sequence-1)
		}
		item = c.history.inheritItem(item)
		c.facts.Through = item.Sequence
		if visitItem != nil {
			visitItem(item, offset)
		}
		return nil
	}

	var initialized []operation.Operation
	switch value := item.Data.(type) {
	case inbox.Input:
		// The typed item decoder has already validated the input envelope.
		op, err := inputOperation(value)
		if err != nil {
			return err
		}
		if op.ID != "" {
			if _, exists := c.projection.operations[op.ID]; exists {
				return fmt.Errorf("operation intent ID already exists")
			}
			initialized = []operation.Operation{op}
		}
	case session.Turn:
		if err := c.history.acceptTurn(c.id, value); err != nil {
			return err
		}
	case sessionstore.ModelResponse:
		if err := c.history.acceptResponse(c.id, value.TurnID); err != nil {
			return err
		}
	case sessionstore.ToolCallStatus:
		initialize, err := c.history.acceptToolCallStatus(c.id, value, r.Operations, func(id operation.ID) bool {
			_, exists := c.projection.operations[id]
			return exists
		})
		if err != nil {
			return err
		}
		if initialize {
			initialized = r.Operations
		}
		item = analysisItem(r, false)
	case contextstate.Event:
		if err := c.projection.applyExplicit(value); err != nil {
			return err
		}
	case sessionstore.HostRecord:
	case sessionstore.Fork:
		return fmt.Errorf("fork requires inherited history replay")
	default:
		return fmt.Errorf("unexpected owned item kind %q", item.Kind)
	}
	for _, op := range initialized {
		c.projection.setOperation(c.id, op)
	}
	// All fallible validation precedes the infallible analysis observer.
	o := c.projection.contextObserver(c.id, item.Sequence, item.RecordedAt, &c.facts)
	o.observeItem(r)
	c.history.itemSequence, c.facts.Through = item.Sequence, item.Sequence
	if visitItem != nil {
		visitItem(item, offset)
	}
	if visitOperation != nil {
		for _, op := range initialized {
			visitOperation(op)
		}
	}
	return nil
}

func (c *AnalysisCursor) readOperation(r operationRecord, offset int64) error {
	op := r.Operation
	if err := validateOperation(op); err != nil {
		return err
	}
	previous, exists := c.projection.operations[op.ID]
	if !exists {
		return fmt.Errorf("save operation %q in session %q: %w", op.ID, c.id, fs.ErrNotExist)
	}
	if previous.typ != op.Type || previous.version != op.Version {
		return fmt.Errorf("save operation %q: type and version cannot change", op.ID)
	}
	c.projection.setOperation(c.id, op)
	o := c.projection.contextObserver(c.id, c.history.itemSequence, r.RecordedAt, &c.facts)
	o.observeOperation(op, previous.status, offset)
	return nil
}
