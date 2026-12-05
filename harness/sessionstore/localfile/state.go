package localfile

import (
	"fmt"
	"io/fs"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

type toolCallStatusKey struct {
	turnID session.TurnID
	callID string
}

type sessionHead struct {
	Snapshot           sessionstore.Snapshot
	ContextProjection  contextstate.Projection
	ContextFacts       contextFacts
	Operations         []operation.Operation
	operationPositions map[operation.ID]int
	historyHead
}

// historyHead tracks canonical item and turn identity without retaining items.
// Both replay and the incremental analysis reader enforce these invariants.
type historyHead struct {
	itemSequence     sessionstore.Sequence
	latestTurnID     session.TurnID
	turns            map[session.TurnID]struct{}
	ownedTurns       map[session.TurnID]struct{}
	respondedTurns   map[session.TurnID]struct{}
	toolCallStatuses map[toolCallStatusKey]struct{}
}

type storedState struct {
	sessionHead
	Items []sessionstore.Item
}

func newStoredState(id session.ID, createdAt time.Time) storedState {
	return storedState{
		sessionHead: newSessionHead(id, createdAt),
	}
}

func newSessionHead(id session.ID, createdAt time.Time) sessionHead {
	return sessionHead{
		Snapshot: sessionstore.Snapshot{
			Session: session.Session{ID: id, CreatedAt: createdAt},
		},
		historyHead:        newHistoryHead(),
		operationPositions: make(map[operation.ID]int),
	}
}

func newHistoryHead() historyHead {
	return historyHead{
		turns:            make(map[session.TurnID]struct{}),
		ownedTurns:       make(map[session.TurnID]struct{}),
		respondedTurns:   make(map[session.TurnID]struct{}),
		toolCallStatuses: make(map[toolCallStatusKey]struct{}),
	}
}

// appendOperations grows by element count so Operation layout changes do not
// introduce extra slice growth steps through allocator size-class rounding.
func (head *sessionHead) appendOperations(values ...operation.Operation) {
	required := len(head.Operations) + len(values)
	if required > cap(head.Operations) {
		capacity := cap(head.Operations)
		if capacity == 0 {
			capacity = 1
		}
		for capacity < required {
			growth := capacity
			if capacity >= 1024 {
				growth = capacity / 2
			}
			if growth > int(^uint(0)>>1)-capacity {
				capacity = required
				break
			}
			capacity += growth
		}
		operations := make([]operation.Operation, len(head.Operations), capacity)
		copy(operations, head.Operations)
		head.Operations = operations
	}
	head.Operations = append(head.Operations, values...)
}

func (head *sessionHead) appendInput(
	input inbox.Input,
	recordedAt time.Time,
) (sessionstore.Item, error) {
	id := head.Snapshot.Session.ID
	if err := input.Validate(); err != nil {
		return sessionstore.Item{}, fmt.Errorf("append input to session %q: %w", id, err)
	}

	op, err := inputOperation(input)
	if err != nil {
		return sessionstore.Item{}, err
	}
	if op.ID != "" {
		if _, exists := head.operationPositions[op.ID]; exists {
			return sessionstore.Item{}, fmt.Errorf("operation intent ID already exists")
		}
		head.operationPositions[op.ID] = len(head.Operations)
		head.appendOperations(op)
	}
	return head.appendItem(sessionstore.ItemInput, input, recordedAt), nil
}

// inputOperation reads the operation initialized by an owned control input.
func inputOperation(input inbox.Input) (operation.Operation, error) {
	if input.Kind != inbox.InputControl {
		return operation.Operation{}, nil
	}
	c, err := input.DecodeControlMessage()
	if err != nil || c.Mode != inbox.DispatchOperation {
		return operation.Operation{}, err
	}
	op, err := sessionstore.DecodeOperationIntent(input)
	if err != nil {
		return operation.Operation{}, err
	}
	return op, validateOperation(op)
}

func (head *sessionHead) appendTurn(
	turn session.Turn,
	recordedAt time.Time,
) (sessionstore.Item, error) {
	if err := head.acceptTurn(head.Snapshot.Session.ID, turn); err != nil {
		return sessionstore.Item{}, err
	}
	return head.appendItem(sessionstore.ItemTurn, turn, recordedAt), nil
}

func (head *historyHead) acceptTurn(id session.ID, turn session.Turn) error {
	if turn.ID == "" {
		return fmt.Errorf("append turn to session %q: turn ID is empty", id)
	}
	if turn.PreviousTurnID != head.latestTurnID {
		return fmt.Errorf(
			"append turn %q to session %q: previous turn is %q, want %q",
			turn.ID,
			id,
			turn.PreviousTurnID,
			head.latestTurnID,
		)
	}
	if _, exists := head.turns[turn.ID]; exists {
		return fmt.Errorf("append turn %q: %w", turn.ID, fs.ErrExist)
	}

	head.turns[turn.ID] = struct{}{}
	head.ownedTurns[turn.ID] = struct{}{}
	head.latestTurnID = turn.ID
	return nil
}

func (head *sessionHead) appendModelResponse(
	response sessionstore.ModelResponse,
	recordedAt time.Time,
) (sessionstore.Item, error) {
	if err := head.acceptResponse(head.Snapshot.Session.ID, response.TurnID); err != nil {
		return sessionstore.Item{}, err
	}
	return head.appendItem(sessionstore.ItemModelResponse, response, recordedAt), nil
}

func (head *historyHead) acceptResponse(id session.ID, turnID session.TurnID) error {
	if _, exists := head.ownedTurns[turnID]; !exists {
		return fmt.Errorf(
			"append model response to session %q for turn %q: %w",
			id,
			turnID,
			fs.ErrNotExist,
		)
	}
	if _, exists := head.respondedTurns[turnID]; exists {
		return fmt.Errorf(
			"append model response for turn %q: %w",
			turnID,
			fs.ErrExist,
		)
	}
	head.respondedTurns[turnID] = struct{}{}
	return nil
}

func (head *sessionHead) appendToolCallStatus(
	status sessionstore.ToolCallStatus,
	operations []operation.Operation,
	recordedAt time.Time,
) (sessionstore.Item, error) {
	initialize, err := head.acceptToolCallStatus(head.Snapshot.Session.ID, status, operations, func(id operation.ID) bool {
		_, exists := head.operationPositions[id]
		return exists
	})
	if err != nil {
		return sessionstore.Item{}, err
	}
	if initialize {
		for _, value := range operations {
			head.operationPositions[value.ID] = len(head.Operations)
			head.appendOperations(value)
		}
	}
	return head.appendItem(sessionstore.ItemToolCallStatus, status, recordedAt), nil
}

func (head *historyHead) acceptToolCallStatus(id session.ID, status sessionstore.ToolCallStatus,
	operations []operation.Operation, hasOperation func(operation.ID) bool,
) (bool, error) {
	if _, exists := head.ownedTurns[status.TurnID]; !exists {
		return false, fmt.Errorf(
			"append tool-call status to session %q for turn %q: %w",
			id,
			status.TurnID,
			fs.ErrNotExist,
		)
	}
	if status.CallID == "" {
		return false, fmt.Errorf(
			"append tool-call status for turn %q: call ID is empty",
			status.TurnID,
		)
	}
	key := toolCallStatusKey{turnID: status.TurnID, callID: status.CallID}
	if _, exists := head.toolCallStatuses[key]; exists {
		return false, nil
	}
	seen := make(map[operation.ID]struct{}, len(operations))
	for index, value := range operations {
		if err := validateOperation(value); err != nil {
			return false, fmt.Errorf("initialize operation %d: %w", index, err)
		}
		if _, exists := seen[value.ID]; exists {
			return false, fmt.Errorf(
				"initialize operation %q: %w",
				value.ID,
				fs.ErrExist,
			)
		}
		seen[value.ID] = struct{}{}
		if hasOperation(value.ID) {
			return false, fmt.Errorf(
				"initialize operation %q: %w",
				value.ID,
				fs.ErrExist,
			)
		}
	}
	if err := validateStatusOperationReferences(status.Status, operations); err != nil {
		return false, fmt.Errorf(
			"append tool-call status for turn %q and call %q: %w",
			status.TurnID,
			status.CallID,
			err,
		)
	}

	head.toolCallStatuses[key] = struct{}{}
	return true, nil
}

func (state *storedState) appendInput(input inbox.Input, recordedAt time.Time) error {
	item, err := state.sessionHead.appendInput(input, recordedAt)
	if err != nil {
		return err
	}
	state.Items = append(state.Items, item)
	return nil
}

func (state *storedState) appendTurn(turn session.Turn, recordedAt time.Time) error {
	item, err := state.sessionHead.appendTurn(turn, recordedAt)
	if err != nil {
		return err
	}
	state.Items = append(state.Items, item)
	return nil
}

func (state *storedState) appendModelResponse(
	response sessionstore.ModelResponse,
	recordedAt time.Time,
) error {
	item, err := state.sessionHead.appendModelResponse(response, recordedAt)
	if err != nil {
		return err
	}
	state.Items = append(state.Items, item)
	return nil
}

func (state *storedState) appendToolCallStatus(
	status sessionstore.ToolCallStatus,
	operations []operation.Operation,
	recordedAt time.Time,
) error {
	item, err := state.sessionHead.appendToolCallStatus(status, operations, recordedAt)
	if err != nil {
		return err
	}
	status.Operations = operations
	item.Data = status
	state.Items = append(state.Items, item)
	return nil
}

func validateStatusOperationReferences(
	status tool.CallStatus,
	operations []operation.Operation,
) error {
	if status.Error != "" {
		if len(status.WaitingFor) != 0 {
			return fmt.Errorf("error status cannot wait for operations")
		}
		if len(operations) != 0 {
			return fmt.Errorf("error status cannot initialize operations")
		}
		return nil
	}
	if len(operations) == 0 {
		return fmt.Errorf("successful status must initialize at least one operation")
	}
	if len(status.WaitingFor) != len(operations) {
		return fmt.Errorf(
			"status waits for %d operations, initialized %d",
			len(status.WaitingFor),
			len(operations),
		)
	}

	initialized := make(map[operation.ID]struct{}, len(operations))
	for _, value := range operations {
		initialized[value.ID] = struct{}{}
	}
	waiting := make(map[operation.ID]struct{}, len(status.WaitingFor))
	for _, id := range status.WaitingFor {
		if _, exists := waiting[id]; exists {
			return fmt.Errorf("status repeats operation %q", id)
		}
		waiting[id] = struct{}{}
		if _, exists := initialized[id]; !exists {
			return fmt.Errorf("status waits for operation %q that was not initialized", id)
		}
	}
	return nil
}

func (head *sessionHead) saveOperation(value operation.Operation) error {
	if err := validateOperation(value); err != nil {
		return err
	}
	index, exists := head.operationPositions[value.ID]
	if !exists {
		return fmt.Errorf(
			"save operation %q in session %q: %w",
			value.ID,
			head.Snapshot.Session.ID,
			fs.ErrNotExist,
		)
	}
	existing := head.Operations[index]
	if existing.Type != value.Type || existing.Version != value.Version {
		return fmt.Errorf("save operation %q: type and version cannot change", value.ID)
	}
	head.Operations[index] = value
	return nil
}

func (state storedState) resume() sessionstore.ResumeState {
	externalInputIDs := make([]inbox.ID, 0)
	pending := make(map[operation.ID]struct{})
	for _, item := range state.Items {
		switch item.Kind {
		case sessionstore.ItemInput:
			input := item.Data.(inbox.Input)
			if op, err := sessionstore.DecodeOperationIntent(input); err == nil {
				pending[op.ID] = struct{}{}
			}
			if input.Kind == inbox.InputExternal {
				externalInputIDs = append(externalInputIDs, input.ID)
			}
		case sessionstore.ItemToolCallStatus:
			for _, value := range item.Data.(sessionstore.ToolCallStatus).Operations {
				if terminalOperationStatus(value.Status) {
					delete(pending, value.ID)
				} else {
					pending[value.ID] = struct{}{}
				}
			}
		}
	}
	var operations []operation.Operation
	for _, value := range state.Operations {
		_, unrecorded := pending[value.ID]
		if !terminalOperationStatus(value.Status) || unrecorded {
			operations = append(operations, value)
		}
	}
	return sessionstore.ResumeState{
		Snapshot:         state.Snapshot,
		Operations:       operations,
		ExternalInputIDs: externalInputIDs,
	}
}

func forkStoredState(
	parent storedState,
	id session.ID,
	previousTurnID session.TurnID,
	createdAt time.Time,
) (storedState, error) {
	boundary := -1
	for index, item := range parent.Items {
		if boundary >= 0 && item.Kind == sessionstore.ItemTurn {
			break
		}
		switch item.Kind {
		case sessionstore.ItemTurn:
			if item.Data.(session.Turn).ID == previousTurnID {
				boundary = index
			}
		case sessionstore.ItemModelResponse:
			if item.Data.(sessionstore.ModelResponse).TurnID == previousTurnID {
				boundary = index
			}
		case sessionstore.ItemToolCallStatus:
			if item.Data.(sessionstore.ToolCallStatus).TurnID == previousTurnID {
				boundary = index
			}
		}
	}
	if boundary < 0 {
		return storedState{}, fmt.Errorf(
			"fork session %q at turn %q: %w",
			parent.Snapshot.Session.ID,
			previousTurnID,
			fs.ErrNotExist,
		)
	}

	state := newStoredState(id, createdAt)
	for _, item := range parent.Items[:boundary+1] {
		state.inheritItem(item)
	}
	state.appendFork(sessionstore.Fork{
		ParentID:       parent.Snapshot.Session.ID,
		PreviousTurnID: previousTurnID,
	}, createdAt)
	return state, nil
}

func (head *historyHead) appendItem(
	kind sessionstore.ItemKind,
	data any,
	recordedAt time.Time,
) sessionstore.Item {
	head.itemSequence++
	return sessionstore.Item{
		Sequence:   head.itemSequence,
		RecordedAt: recordedAt,
		Kind:       kind,
		Data:       data,
	}
}

func (state *storedState) appendFork(value sessionstore.Fork, recordedAt time.Time) {
	state.Items = append(
		state.Items,
		state.appendItem(sessionstore.ItemFork, value, recordedAt),
	)
	state.resetOwnedState()
}

func (state *storedState) inheritItem(item sessionstore.Item) {
	item = state.historyHead.inheritItem(item)
	if item.Kind == sessionstore.ItemFork {
		state.resetOwnedOperationsAndContext()
	}
	state.Items = append(state.Items, item)
}

func (head *historyHead) inheritItem(item sessionstore.Item) sessionstore.Item {
	head.itemSequence = item.Sequence
	switch item.Kind {
	case sessionstore.ItemTurn:
		turn := item.Data.(session.Turn)
		head.turns[turn.ID] = struct{}{}
		head.ownedTurns[turn.ID] = struct{}{}
		head.latestTurnID = turn.ID
	case sessionstore.ItemModelResponse:
		response := item.Data.(sessionstore.ModelResponse)
		head.respondedTurns[response.TurnID] = struct{}{}
	case sessionstore.ItemToolCallStatus:
		status := item.Data.(sessionstore.ToolCallStatus)
		status.Operations = nil
		item.Data = status
		head.toolCallStatuses[toolCallStatusKey{
			turnID: status.TurnID,
			callID: status.CallID,
		}] = struct{}{}
	case sessionstore.ItemFork:
		head.resetOwnedHistory()
	}
	return item
}

func (head *sessionHead) resetOwnedState() {
	head.resetOwnedHistory()
	head.resetOwnedOperationsAndContext()
}

func (head *sessionHead) resetOwnedOperationsAndContext() {
	head.ContextProjection = contextstate.Projection{}
	head.ContextFacts = contextFacts{}
	head.Operations = nil
	head.operationPositions = make(map[operation.ID]int)
}

func (head *historyHead) resetOwnedHistory() {
	head.ownedTurns = make(map[session.TurnID]struct{})
	head.respondedTurns = make(map[session.TurnID]struct{})
	head.toolCallStatuses = make(map[toolCallStatusKey]struct{})
}

func validateOperation(value operation.Operation) error {
	if value.ID == "" {
		return fmt.Errorf("operation ID is empty")
	}
	if value.Type == "" {
		return fmt.Errorf("operation %q type is empty", value.ID)
	}
	if value.Version == 0 {
		return fmt.Errorf("operation %q version is zero", value.ID)
	}
	switch value.Status {
	case operation.StatusReady,
		operation.StatusAwaiting,
		operation.StatusCanceling,
		operation.StatusCompleted,
		operation.StatusFailed,
		operation.StatusCanceled:
	default:
		return fmt.Errorf("operation %q has unsupported status %q", value.ID, value.Status)
	}
	if value.State != nil && !value.State.IsValid() {
		return fmt.Errorf("operation %q state is not valid JSON", value.ID)
	}
	if value.Idempotency() != nil && !value.Idempotency().IsValid() {
		return fmt.Errorf("operation %q idempotency data is not valid JSON", value.ID)
	}
	return nil
}

// The live writer validates later checkpoints using identity, type and version,
// and projects their transitions using status. Terminal State stays on disk.
func writeHeadOperation(op operation.Operation) operation.Operation {
	if terminalOperationStatus(op.Status) {
		op.State = nil
	}
	return op
}

func terminalOperationStatus(status operation.Status) bool {
	switch status {
	case operation.StatusCompleted, operation.StatusFailed, operation.StatusCanceled:
		return true
	default:
		return false
	}
}
