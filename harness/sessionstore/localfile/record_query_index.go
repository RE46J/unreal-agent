package localfile

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io/fs"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/internal/jsonspan"
)

// Project positions from canonical envelopes without retaining payloads.
// Keep operations in initial order; each checkpoint replaces the latest
// position, attribution and start status, not the operation's position in order.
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
	span := recordQuerySpan{Offset: offset, Size: int64(len(line))}
	switch row.Type {
	case recordOperation:
		if head.itemSequence < v.index.Inherited {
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
		previous := &v.index.Operations[pos]
		if previous.Type != op.Type || previous.Version != op.Version {
			return fmt.Errorf("save operation %q: type and version cannot change", op.ID)
		}
		previous.Intent = 0
		previous.Span = row.Data.Operation
		previous.Span.Offset += offset
		previous.Status, previous.At = op.Status, row.Data.RecordedAt
		previous.Handle, previous.Start = recordPeer(v.ID, op)
		v.index.Checkpoints = append(v.index.Checkpoints, recordQueryCheckpoint{Span: span, Position: pos, At: row.Data.RecordedAt})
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
	inherited := i.Sequence <= v.index.Inherited
	if len(row.Data.Operations) != 0 && (inherited || i.Kind != sessionstore.ItemToolCallStatus) {
		return fmt.Errorf("item %d cannot initialize operations", i.Sequence)
	}
	item := sessionstore.Item{Sequence: i.Sequence, Kind: i.Kind, RecordedAt: i.RecordedAt}
	entry := recordQueryItem{Span: span, At: i.RecordedAt}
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
		var response struct {
			TurnID   session.TurnID
			Response struct {
				Output []struct {
					Type llm.ItemType
					Data struct{ Role llm.Role }
				}
			}
		}
		if err := json.Unmarshal(data, &response); err != nil {
			return err
		}
		for _, part := range response.Response.Output {
			switch part.Type {
			case llm.ItemMessage:
				if part.Data.Role == llm.RoleAssistant {
					entry.Kinds |= kindAssistant
				}
			case llm.ItemToolCall:
				entry.Kinds |= kindCall
			}
		}
		if inherited {
			item.Data = sessionstore.ModelResponse{TurnID: response.TurnID}
		} else if err := head.acceptResponse(v.ID, response.TurnID); err != nil {
			return err
		}
	case sessionstore.ItemInput:
		if err := v.indexInput(data, i.Sequence, &entry); err != nil {
			return err
		}
	case sessionstore.ItemHostRecord:
		var host struct {
			Kind                string
			ProjectInstructions jsonspan.Span
			Configuration       jsonspan.Span
			ChildReview         *struct{ Handle operation.ID }
			Artifact, Finish    *struct{}
		}
		if err := json.Unmarshal(data, &host); err != nil {
			return err
		}
		if host.ChildReview != nil {
			entry.Handles = []operation.ID{host.ChildReview.Handle}
		}
		if host.Artifact != nil {
			entry.Kinds |= kindArtifact
		}
		if host.Finish != nil {
			entry.Kinds |= kindReport
		}
		entry.CheckAccess = host.Kind == "configuration" || len(host.ProjectInstructions.Value(data)) != 0
		if host.Kind == "configuration" {
			v.index.Configurations = append(v.index.Configurations, i.Sequence)
			var c struct {
				Workspace   string
				ChildID     session.ID
				OperationID operation.ID
			}
			if v.index.ConfigHandle == "" && json.Unmarshal(host.Configuration.Value(data), &c) == nil && c.ChildID == v.ID {
				v.index.ConfigHandle = c.OperationID
				var route struct{ ParentID session.ID }
				if json.Unmarshal(host.Configuration.Value(data), &route) == nil && route.ParentID != "" && identity.ChildID(route.ParentID, c.OperationID) == v.ID {
					v.index.ConfigParent = route.ParentID
				}
			}
		}
	case sessionstore.ItemToolCallStatus:
		var receipt struct {
			TurnID session.TurnID
			CallID string
			Status struct {
				Error          string
				ErrorTruncated bool
				OriginalError  jsonspan.Span
				WaitingFor     []operation.ID
			}
		}
		if err := json.Unmarshal(data, &receipt); err != nil {
			return err
		}
		if receipt.Status.Error != "" && (!receipt.Status.ErrorTruncated || len(receipt.Status.OriginalError.Value(data)) > 2) {
			entry.Kinds |= kindError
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
			// A multi-operation receipt matches each handle encountered by
			// findRecordItem, including the inherited default before a start.
			handle, _ := recordPeer(v.ID, op)
			if handle != "" || len(ops) == 0 && len(row.Data.Operations) > 1 {
				entry.Handles = append(entry.Handles, handle)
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
				location.Offset += offset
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
	v.index.Items = append(v.index.Items, entry)
	return nil
}

func (v *RecordQueryView) indexInput(data []byte, seq sessionstore.Sequence, entry *recordQueryItem) error {
	var inputHeader struct {
		Kind    inbox.InputKind
		Payload jsonspan.Span
	}
	if err := json.Unmarshal(data, &inputHeader); err != nil {
		return err
	}
	switch inputHeader.Kind {
	case inbox.InputExternal:
		entry.Kinds = kindUser
		return nil
	case inbox.InputPeer:
		in := inbox.Input{Kind: inbox.InputPeer, Payload: inputHeader.Payload.Value(data)}
		if peer, err := in.DecodePeerMessage(); err == nil {
			entry.Kinds = kindPeer
			entry.Handles = []operation.ID{operation.ID(peer.Handle)}
		}
		return nil
	case inbox.InputControl:
	default:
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
	if seq <= v.index.Inherited {
		// Inherited intents are searchable items, not owned operations.
		if op, err := sessionstore.DecodeOperationIntent(input); err == nil {
			if h, _ := recordPeer(v.ID, op); h != "" {
				entry.Handles = []operation.ID{h}
			}
		}
		return nil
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
	if h := v.addOperation(op, recordQuerySpan{}, seq, entry.At); h != "" {
		entry.Handles = []operation.ID{h}
	}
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
	if header.Type == operation.TypeRemoteJob {
		var op operation.Operation
		if err := json.Unmarshal(data, &op); err != nil {
			return operation.Operation{}, err
		}
		return op, nil
	}
	op := operation.Operation{ID: header.ID, Type: header.Type, Version: header.Version, Status: header.Status}
	return op, nil
}

func (v *RecordQueryView) addOperation(op operation.Operation, span recordQuerySpan, intent sessionstore.Sequence, at time.Time) operation.ID {
	v.positions[op.ID] = len(v.index.Operations)
	handle, start := recordPeer(v.ID, op)
	v.index.Operations = append(v.index.Operations, recordQueryOperation{
		ID: op.ID, Type: op.Type, Version: op.Version, Status: op.Status,
		Span: span, Intent: intent, At: at, Handle: handle, Start: start,
	})
	return handle
}

func recordPeer(parent session.ID, op operation.Operation) (operation.ID, bool) {
	if op.Type != operation.TypeRemoteJob {
		return "", false
	}
	p, ok := identity.OperationPlan(op)
	if !ok {
		return "", false
	}
	start := p.Action == "start" && p.ParentID == parent && (p.ChildID == "" || p.ChildID == identity.ChildID(parent, op.ID))
	return p.RecordHandle(op.ID, ""), start
}
