package analysis

import (
	"time"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// Retain the historical 256-item page boundaries for receipt timing: the
// first page starts with the previous observation's state, later pages start
// with the latest state, and each page overlays receipts in item order.
const treePageSize = 256

// Stage only the new receipts' timing inputs until the latest states are known.
type treeReceiptBatch struct {
	after    sessionstore.Sequence
	before   map[operation.ID]operation.Status // changed IDs' status at the beginning of the batch
	receipts []treeReceipt
}

type treeReceipt struct {
	call       *call
	sequence   sessionstore.Sequence
	at         time.Time
	waitingFor []operation.ID
	eventIndex int // position before this item's tool-status event
	ops        []receiptOp
}

type receiptOp struct {
	id     operation.ID
	status operation.Status
	name   string
}

func (a *Accumulator) stageTreeReceipt(c *call, sequence sessionstore.Sequence, at time.Time, ops []operation.Operation) {
	if c.failed || len(c.waitingFor) == 0 {
		c.end, c.endSequence = at, sequence
		if len(ops) == 0 {
			return
		}
	}
	r := treeReceipt{call: c, sequence: sequence, at: at, waitingFor: c.waitingFor, eventIndex: len(a.events)}
	if c.failed {
		r.waitingFor = nil
	}
	for _, op := range ops {
		var name string
		if !a.childOnly {
			name = viewer.SafeText(op.ToolName)
		}
		r.ops = append(r.ops, receiptOp{op.ID, op.Status, name})
	}
	a.treeReceipts.receipts = append(a.treeReceipts.receipts, r)
}

func (a *Accumulator) finishTreeReceipts(through sessionstore.Sequence) {
	batch := &a.treeReceipts
	defer func() { *batch = treeReceiptBatch{after: through} }()
	if len(batch.receipts) == 0 {
		return
	}
	var page sessionstore.Sequence
	overrides := make(map[operation.ID]operation.Status)
	statusOf := func(id operation.ID) operation.Status {
		if status, ok := overrides[id]; ok {
			return status
		}
		if page == 0 {
			if status, ok := batch.before[id]; ok {
				return status
			}
		}
		return a.operationStatus(id)
	}
	type insertion struct {
		index int
		event Event
	}
	var insertions []insertion
	for _, r := range batch.receipts {
		if next := (r.sequence - batch.after - 1) / treePageSize; next != page {
			page = next
			clear(overrides)
		}
		for _, op := range r.ops {
			if !a.childOnly && !r.at.IsZero() && statusOf(op.id) != op.status {
				insertions = append(insertions, insertion{r.eventIndex,
					Event{At: r.at, Kind: "operation " + string(op.status), Name: op.name}})
			}
			overrides[op.id] = op.status
		}
		if r.sequence >= r.call.endSequence && terminalWait(r.waitingFor, statusOf) != "" {
			r.call.end, r.call.endSequence = r.at, r.sequence
		}
	}
	// Splice into the item-order timeline before timestamps are sorted, so
	// receipts with equal RecordedAt keep their canonical sequence order.
	if len(insertions) > 0 {
		oldLen := len(a.events)
		a.events = append(a.events, make([]Event, len(insertions))...)
		end := len(a.events)
		for i := len(insertions) - 1; i >= 0; i-- {
			in := insertions[i]
			n := oldLen - in.index
			copy(a.events[end-n:end], a.events[in.index:oldLen])
			end -= n + 1
			a.events[end] = in.event
			oldLen = in.index
		}
	}
}
