package localfile

import (
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/record"
)

// An item can expose multiple parts. Every item can also be queried as its
// original JSONL line; no part mask is required for that case.
type recordKinds uint8

const (
	kindUser recordKinds = 1 << iota
	kindPeer
	kindAssistant
	kindCall
	kindError
	kindReport
	kindArtifact
)

var itemKinds = map[record.Kind]recordKinds{
	record.UserMessage: kindUser, record.PeerMessage: kindPeer,
	record.AssistantMessage: kindAssistant, record.ToolCall: kindCall,
	record.ToolError: kindError, record.ChildReport: kindReport, record.Artifact: kindArtifact,
}

func (i recordQueryItem) matches(q record.Query, fallback operation.ID) bool {
	if !q.IncludesTime(i.At) || q.Kind != "" && q.Kind != record.SessionItem && i.Kinds&itemKinds[q.Kind] == 0 {
		return false
	}
	if q.Handle == "" {
		return true
	}
	if len(i.Handles) == 0 {
		return string(fallback) == q.Handle
	}
	for _, handle := range i.Handles {
		if string(handle) == q.Handle || handle == "" && string(fallback) == q.Handle {
			return true
		}
	}
	return false
}

// OperationHandle attributes all checkpoints, including older ones, to the
// latest operation in this prefix, without fetching its potentially large state.
func (v *RecordQueryView) OperationHandle(id, fallback operation.ID) operation.ID {
	if pos, ok := v.positions[id]; ok {
		return v.index.Operations[pos].handle(fallback)
	}
	return fallback
}

func (op recordQueryOperation) handle(fallback operation.ID) operation.ID {
	if op.Handle != "" {
		return op.Handle
	}
	return fallback
}

func (op recordQueryOperation) matchesHandle(q record.Query, fallback operation.ID) bool {
	return q.Handle == "" || q.Handle == string(op.ID) || q.Handle == string(op.handle(fallback))
}

// Compare individual timestamps rather than assuming chronological order.
// This covers clock changes, forks and older checkpoints without a timestamp.
func (idx *recordQueryIndex) matches(q record.Query, handle operation.ID) bool {
	if q.Kind == "" && q.Handle == "" && q.From.IsZero() && q.Before.IsZero() {
		return true
	}
	if handle == "" {
		handle = idx.ConfigHandle
	}
	if q.Kind == "" || q.Kind == record.SessionItem || itemKinds[q.Kind] != 0 {
		for _, item := range idx.Items {
			if item.matches(q, handle) {
				return true
			}
		}
	}
	if q.Kind == "" || q.Kind == record.OperationOutput {
		for _, op := range idx.Operations {
			if terminalOperationStatus(op.Status) && q.IncludesTime(op.At) && op.matchesHandle(q, handle) {
				return true
			}
		}
	}
	if q.Kind == "" || q.Kind == record.OperationCheckpoint {
		for _, c := range idx.Checkpoints {
			if q.IncludesTime(c.At) && idx.Operations[c.Position].matchesHandle(q, handle) {
				return true
			}
		}
	}
	return false
}

func (idx *recordQueryIndex) starts() []operation.ID {
	var starts []operation.ID
	for _, op := range idx.Operations {
		if op.Start {
			starts = append(starts, op.ID)
		}
	}
	return starts
}
