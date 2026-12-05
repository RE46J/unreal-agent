package localfile

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io/fs"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/internal/jsonspan"
)

// Project positions from canonical envelopes without materializing transcript
// or Operation bodies. Use the replay identity rules for operation starts and
// updates, not the order in which a final checkpoint happens to be written.
func (v *RecordQueryView) indexRecord(head *historyHead, line []byte, offset int64) error {
	var row struct {
		Type recordType `json:"type"`
		Data struct {
			Item struct {
				Sequence   sessionstore.Sequence
				Kind       sessionstore.ItemKind
				RecordedAt time.Time
				Data       jsonspan.Span
			}
			Operation  recordQuerySpan
			Operations []recordQuerySpan
			RecordedAt time.Time
		} `json:"data"`
	}
	if err := json.Unmarshal(line, &row); err != nil {
		return err
	}
	span := recordQuerySpan{offset: offset, size: int64(len(line))}
	switch row.Type {
	case recordOperation:
		if head.itemSequence < v.inherited {
			return fmt.Errorf("operation record appears in inherited history")
		}
		op, err := recordQueryOperationHeader(row.Data.Operation.value(line))
		if err != nil {
			return err
		}
		if err := validateOperation(op); err != nil {
			return err
		}
		pos, exists := v.positions[op.ID]
		if !exists {
			return fmt.Errorf("save operation %q in session %q: %w", op.ID, v.ID, fs.ErrNotExist)
		}
		previous := &v.operations[pos]
		if previous.typ != op.Type || previous.version != op.Version {
			return fmt.Errorf("save operation %q: type and version cannot change", op.ID)
		}
		previous.intent = 0
		previous.span = row.Data.Operation
		previous.span.offset += offset
		previous.status, previous.at = op.Status, row.Data.RecordedAt
		v.checkpoints = append(v.checkpoints, recordQueryCheckpoint{recordQuerySpan: span, position: pos, at: row.Data.RecordedAt})
		return nil
	case recordItem:
	case recordSession:
		return fmt.Errorf("session record must be first")
	default:
		return fmt.Errorf("unsupported record type %q", row.Type)
	}
	i := row.Data.Item
	data := i.Data.Value(line)
	if i.Sequence != head.itemSequence+1 || i.RecordedAt.IsZero() || len(data) == 0 || data.Kind() == jsontext.KindNull {
		return fmt.Errorf("invalid item %d", i.Sequence)
	}
	inherited := i.Sequence <= v.inherited
	if len(row.Data.Operations) != 0 && (inherited || i.Kind != sessionstore.ItemToolCallStatus) {
		return fmt.Errorf("item %d cannot initialize operations", i.Sequence)
	}
	item := sessionstore.Item{Sequence: i.Sequence, Kind: i.Kind, RecordedAt: i.RecordedAt}
	var checkAccess bool
	switch i.Kind {
	case sessionstore.ItemFork:
		if !inherited {
			return fmt.Errorf("fork requires inherited history replay")
		}
	case sessionstore.ItemTurn:
		var turn struct{ ID, PreviousTurnID session.TurnID }
		if err := json.Unmarshal(data, &turn); err != nil {
			return err
		}
		value := session.Turn{ID: turn.ID, PreviousTurnID: turn.PreviousTurnID}
		if inherited {
			item.Data = value
		} else if err := head.acceptTurn(v.ID, value); err != nil {
			return err
		}
	case sessionstore.ItemModelResponse:
		var response struct{ TurnID session.TurnID }
		if err := json.Unmarshal(data, &response); err != nil {
			return err
		}
		if inherited {
			item.Data = sessionstore.ModelResponse{TurnID: response.TurnID}
		} else if err := head.acceptResponse(v.ID, response.TurnID); err != nil {
			return err
		}
	case sessionstore.ItemInput:
		if !inherited {
			if err := v.indexIntent(data, item.Sequence, item.RecordedAt); err != nil {
				return err
			}
		}
	case sessionstore.ItemHostRecord:
		var host struct {
			Kind                string
			ProjectInstructions jsonspan.Span
		}
		if err := json.Unmarshal(data, &host); err != nil {
			return err
		}
		checkAccess = host.Kind == "configuration" || len(host.ProjectInstructions.Value(data)) != 0
		if host.Kind == "configuration" {
			v.configurations = append(v.configurations, i.Sequence)
		}
	case sessionstore.ItemToolCallStatus:
		var receipt struct {
			TurnID session.TurnID
			CallID string
			Status struct {
				Error      string
				WaitingFor []operation.ID
			}
		}
		if err := json.Unmarshal(data, &receipt); err != nil {
			return err
		}
		status := sessionstore.ToolCallStatus{TurnID: receipt.TurnID, CallID: receipt.CallID}
		if inherited {
			item.Data = status
			break
		}
		// Later receipts are still searchable Items, but cannot change an
		// Operation's initial ordering or its latest position.
		status.Status = tool.CallStatus{Error: receipt.Status.Error, WaitingFor: receipt.Status.WaitingFor}
		ops := make([]operation.Operation, 0, len(row.Data.Operations))
		for _, location := range row.Data.Operations {
			op, err := recordQueryOperationHeader(location.value(line))
			if err != nil {
				return err
			}
			ops = append(ops, op)
		}
		initialize, err := head.acceptToolCallStatus(v.ID, status, ops, func(id operation.ID) bool {
			_, exists := v.positions[id]
			return exists
		})
		if err != nil {
			return err
		}
		if initialize {
			for n, op := range ops {
				location := row.Data.Operations[n]
				location.offset += offset
				v.addOperation(op, location, 0, i.RecordedAt)
			}
		}
	case sessionstore.ItemContextEvent:
	default:
		return fmt.Errorf("unsupported item kind %q", i.Kind)
	}
	if inherited {
		head.inheritItem(item)
	} else {
		head.itemSequence = i.Sequence
	}
	v.items = append(v.items, recordQueryItem{recordQuerySpan: span, at: i.RecordedAt, checkAccess: checkAccess})
	return nil
}

func (v *RecordQueryView) indexIntent(data []byte, seq sessionstore.Sequence, at time.Time) error {
	var inputHeader struct {
		Kind    inbox.InputKind
		Payload jsonspan.Span
	}
	if err := json.Unmarshal(data, &inputHeader); err != nil {
		return err
	}
	if inputHeader.Kind != inbox.InputControl {
		return nil
	}
	var control struct{ Mode inbox.ControlMode }
	if err := json.Unmarshal(inputHeader.Payload.Value(data), &control); err != nil {
		return err
	}
	if control.Mode != inbox.DispatchOperation {
		return nil
	}
	var input inbox.Input
	if err := json.Unmarshal(data, &input); err != nil {
		return err
	}
	if err := input.Validate(); err != nil {
		return err
	}
	op, err := inputOperation(input)
	if err != nil {
		return err
	}
	if _, exists := v.positions[op.ID]; exists {
		return fmt.Errorf("operation intent ID already exists")
	}
	v.addOperation(op, recordQuerySpan{}, seq, at)
	return nil
}

func recordQueryOperationHeader(data []byte) (operation.Operation, error) {
	var header struct {
		ID      operation.ID
		Type    operation.Type
		Version operation.Version
		Status  operation.Status
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return operation.Operation{}, err
	}
	op := operation.Operation{ID: header.ID, Type: header.Type, Version: header.Version, Status: header.Status}
	return op, nil
}

func (v *RecordQueryView) addOperation(op operation.Operation, span recordQuerySpan, intent sessionstore.Sequence, at time.Time) {
	v.positions[op.ID] = len(v.operations)
	v.operations = append(v.operations, recordQueryOperation{id: op.ID, typ: op.Type, version: op.Version, status: op.Status, span: span, intent: intent, at: at})
}
