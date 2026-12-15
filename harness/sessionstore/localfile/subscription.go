package localfile

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"time"
	"unsafe"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/internal/jsonspan"
)

// SubscriptionCursor tracks the committed prefix for one descendant's allowance
// projection. It contains no record payloads and is independent of UsageCursor.
type SubscriptionCursor struct {
	log       appendCursor
	checked   os.FileInfo
	readErr   error
	inArchive bool // the last read or check resolved the archived record
	sequence  sessionstore.Sequence
	inherited sessionstore.Sequence
	remote    map[operation.ID]subscriptionOperation
	receipts  map[toolCallStatusKey]struct{}
}

// Archived reports whether the last read or check of c found the record in
// the archive, not at its live path.
func (c *SubscriptionCursor) Archived() bool { return c.inArchive }

type subscriptionOperation struct {
	version operation.Version
	first   int
}

// OperationOrder compares the first appearance of two known RemoteJobs.
func (c *SubscriptionCursor) OperationOrder(a, b operation.ID) int {
	return c.remote[a].first - c.remote[b].first
}

// ReadSubscription reads only the newly appended records of one descendant.
// Unchanged files (including an unchanged torn tail or malformed record) need
// only a metadata check, without opening the file. On replacement, reset
// discards the old projection. Observe receives only fields used by the
// allowance and edge projections. The cursor must not be used for another
// session ID.
func (s *Store) ReadSubscription(ctx context.Context, id session.ID, c *SubscriptionCursor, reset func(),
	observe func(sessionstore.Item), apply func(operation.Operation),
) (bytesRead int64, changed bool, err error) {
	if err := context.Cause(ctx); err != nil {
		return 0, false, err
	}
	if old := c.checked; old != nil {
		// Otherwise the open below decides, as before.
		if info, archived, err := s.statResolved(id); err == nil && sameRecordFile(old, info) {
			c.inArchive = archived
			return 0, false, c.readErr
		}
	}
	f, err := s.OpenRecord(id)
	if err != nil {
		return 0, true, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, true, err
	}
	archived := f.Name() != s.sessionPath(id)
	if old := c.checked; old != nil && sameRecordFile(old, info) {
		c.inArchive = archived
		return 0, false, c.readErr
	}
	c.log, err = readCommittedFile(ctx, id, f, info, c.log, func() {
		*c = SubscriptionCursor{}
		reset()
	}, func(_ session.Session, log io.Reader) error {
		// As in analysis, a fork is published with its entire inherited
		// prefix. Its observations survive, but its input intents do not.
		var err error
		c.inherited, err = analysisForkBoundary(ctx, countedLogReader{Reader: log, bytesRead: &bytesRead})
		return err
	}, func(line []byte, offset int64) error {
		if err := c.readRecord(line, observe, apply); err != nil {
			return fmt.Errorf("Session %q subscription record at byte %d: %w", id, offset, err)
		}
		return nil
	}, &bytesRead)
	if context.Cause(ctx) == nil {
		c.checked, c.readErr = info, err
	}
	c.inArchive = archived // after any reset of the cursor
	return bytesRead, true, err
}

func (c *SubscriptionCursor) readRecord(line []byte, observe func(sessionstore.Item), apply func(operation.Operation)) error {
	var row struct {
		Type recordType `json:"type"`
		Data struct {
			Item struct {
				Sequence   sessionstore.Sequence
				RecordedAt time.Time
				Kind       sessionstore.ItemKind
				Data       jsonspan.Span
			}
			Operation  jsonspan.Span
			Operations []jsonspan.Span
		} `json:"data"`
	}
	if err := json.Unmarshal(line, &row); err != nil {
		return err
	}
	switch row.Type {
	case recordOperation:
		if c.sequence < c.inherited {
			return fmt.Errorf("operation record appears in inherited history")
		}
		return c.observeOperation(row.Data.Operation.Value(line), false, apply)
	case recordItem:
	default:
		return fmt.Errorf("unsupported record type %q", row.Type)
	}
	i := row.Data.Item
	data := i.Data.Value(line)
	if i.Sequence != c.sequence+1 || i.RecordedAt.IsZero() || len(data) == 0 || data.Kind() == jsontext.KindNull {
		return fmt.Errorf("invalid item %d", i.Sequence)
	}
	inherited := i.Sequence <= c.inherited
	if len(row.Data.Operations) > 0 && (inherited || i.Kind != sessionstore.ItemToolCallStatus) {
		return fmt.Errorf("item %d cannot initialize operations", i.Sequence)
	}
	item := sessionstore.Item{Sequence: i.Sequence, Kind: i.Kind, RecordedAt: i.RecordedAt}
	switch i.Kind {
	case sessionstore.ItemFork:
		if !inherited {
			return fmt.Errorf("fork requires inherited history replay")
		}
		var fork sessionstore.Fork
		if err := json.Unmarshal(data, &fork); err != nil {
			return err
		}
		observe(item)
	case sessionstore.ItemModelResponse:
		var rr struct {
			AdapterError bool
			Response     struct {
				Provider string
				Usage    struct{ Provider string }
				Stop     llm.StopReason
				Failure  *llm.Failure
			}
		}
		if err := json.Unmarshal(data, &rr); err != nil {
			return err
		}
		r := rr.Response
		item.Data = sessionstore.ModelResponse{AdapterError: rr.AdapterError, Response: llm.Response{
			Provider: r.Provider, Usage: llm.Usage{Provider: r.Usage.Provider}, Stop: r.Stop, Failure: r.Failure,
		}}
		observe(item)
	case sessionstore.ItemHostRecord:
		var envelope struct{ Kind string }
		if err := json.Unmarshal(data, &envelope); err != nil {
			return err
		}
		switch envelope.Kind {
		case "configuration", sessionstore.HostRuntimeApplied, sessionstore.HostActivity:
			var record sessionstore.HostRecord
			if err := json.Unmarshal(data, &record); err != nil {
				return err
			}
			if err := record.Validate(); err != nil {
				return err
			}
			item.Data = record
			observe(item)
		}
	case sessionstore.ItemInput:
		if inherited {
			break
		}
		var inputHeader struct {
			Kind    inbox.InputKind
			Payload jsonspan.Span
		}
		if err := json.Unmarshal(data, &inputHeader); err != nil {
			return err
		}
		if inputHeader.Kind == inbox.InputControl {
			var control struct{ Mode inbox.ControlMode }
			if err := json.Unmarshal(inputHeader.Payload.Value(data), &control); err != nil {
				return err
			}
			if control.Mode != inbox.DispatchOperation {
				break
			}
			var input inbox.Input
			if err := json.Unmarshal(data, &input); err != nil {
				return err
			}
			op, err := inputOperation(input)
			if err != nil {
				return err
			}
			if op.ID != "" {
				if err := c.applyOperation(op, true, apply); err != nil {
					return err
				}
			}
		}
	case sessionstore.ItemToolCallStatus:
		if inherited {
			break
		}
		var receipt struct {
			TurnID session.TurnID
			CallID string
		}
		if err := json.Unmarshal(data, &receipt); err != nil {
			return err
		}
		if receipt.TurnID == "" || receipt.CallID == "" {
			return fmt.Errorf("invalid tool-call receipt identity in item %d", i.Sequence)
		}
		key := toolCallStatusKey{turnID: receipt.TurnID, callID: receipt.CallID}
		if _, repeated := c.receipts[key]; repeated {
			// The writer persists later receipt snapshots, but canonical replay
			// does not initialize or update Operations from them.
			for _, location := range row.Data.Operations {
				var snapshot operation.Operation
				if err := json.Unmarshal(location.Value(line), &snapshot); err != nil {
					return err
				}
			}
			break
		}
		for _, location := range row.Data.Operations {
			if err := c.observeOperation(location.Value(line), true, apply); err != nil {
				return err
			}
		}
		if c.receipts == nil {
			c.receipts = make(map[toolCallStatusKey]struct{})
		}
		c.receipts[key] = struct{}{}
	case sessionstore.ItemTurn, sessionstore.ItemContextEvent:
	default:
		return fmt.Errorf("unknown item kind %q", i.Kind)
	}
	c.sequence = i.Sequence
	return nil
}

func (c *SubscriptionCursor) observeOperation(data []byte, initial bool, apply func(operation.Operation)) error {
	var header struct {
		ID      operation.ID
		Type    operation.Type
		Version operation.Version
		Status  operation.Status
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return err
	}
	if err := validateOperation(operation.Operation{ID: header.ID, Type: header.Type, Version: header.Version, Status: header.Status}); err != nil {
		return err
	}
	if header.Type != operation.TypeRemoteJob {
		return c.applyOperation(operation.Operation{ID: header.ID, Type: header.Type, Version: header.Version}, initial, apply)
	}
	var op operation.Operation
	if err := json.Unmarshal(data, &op); err != nil {
		return err
	}
	return c.applyOperation(op, initial, apply)
}

func (c *SubscriptionCursor) applyOperation(op operation.Operation, initial bool, apply func(operation.Operation)) error {
	old, exists := c.remote[op.ID]
	if exists && (initial || old.version != op.Version || op.Type != operation.TypeRemoteJob) ||
		!exists && !initial && op.Type == operation.TypeRemoteJob {
		return fmt.Errorf("inconsistent remote Operation %q", op.ID)
	}
	if op.Type != operation.TypeRemoteJob {
		return nil
	}
	if initial {
		if c.remote == nil {
			c.remote = make(map[operation.ID]subscriptionOperation)
		}
		c.remote[op.ID] = subscriptionOperation{op.Version, len(c.remote)}
	}
	apply(op)
	return nil
}

// EstimatedRetainedBytes counts occupied slots of the remote and receipt identity indexes.
func (c *SubscriptionCursor) EstimatedRetainedBytes() int64 {
	return int64(len(c.remote))*int64(unsafe.Sizeof(operation.ID(""))+unsafe.Sizeof(subscriptionOperation{})) +
		int64(len(c.receipts))*int64(unsafe.Sizeof(toolCallStatusKey{}))
}
