package sessionstore

import (
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
)

// VisitOperationReferences visits direct references to Operations in the item's
// Session. Model tool calls require a separate lookup of their call receipts.
func VisitOperationReferences(item Item, visit func(operation.ID)) {
	add := func(id operation.ID) {
		if id != "" {
			visit(id)
		}
	}
	switch data := item.Data.(type) {
	case ToolCallStatus:
		for _, id := range data.Status.WaitingFor {
			add(id)
		}
		for _, op := range data.Operations {
			add(op.ID)
		}
	case inbox.Input:
		if data.Kind != inbox.InputControl {
			return
		}
		if control, err := data.DecodeControlMessage(); err == nil {
			switch value := control.Parameters.(type) {
			case inbox.OperationIntent:
				add(operation.ID(value.OperationID))
			case inbox.CancelRequest:
				add(operation.ID(value.OperationID))
			}
		}
	case HostRecord:
		switch data.Kind {
		case "finish":
			if data.Finish != nil {
				add(data.Finish.OperationID)
			}
		case HostChildReview:
			if data.ChildReview != nil {
				add(operation.ID(data.ChildReview.Handle))
			}
		}
	}
}
