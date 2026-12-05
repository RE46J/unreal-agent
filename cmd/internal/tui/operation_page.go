package tui

import (
	"context"
	"maps"
	"slices"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

type operationPosition struct {
	index            int
	revision         uint64
	priorGeneration  bool
	historyReference sessionstore.Sequence
}

// Forward and backward pages may overlap; their revisions are per operation,
// since a newer View may cover a different part of the transcript. Keep only
// display metadata and safe receipt reasons.
func (m *Model) mergeOperations(revision uint64, ops []operation.Operation, removed []operation.ID) {
	if len(ops) == 0 && len(removed) == 0 {
		return
	}
	if m.operationPositions == nil {
		m.operationPositions = make(map[operation.ID]operationPosition, len(ops))
		m.unfinishedOperations = make(map[operation.ID]struct{})
		m.state.operationReasons = make(map[operation.ID]string)
	}
	for _, id := range removed {
		if pos, ok := m.operationPositions[id]; ok && revision >= pos.revision {
			last := len(m.state.Operations) - 1
			if pos.index != last {
				op := m.state.Operations[last]
				m.state.Operations[pos.index] = op
				moved := m.operationPositions[op.ID]
				moved.index = pos.index
				m.operationPositions[op.ID] = moved
			}
			m.state.Operations[last] = operation.Operation{}
			m.state.Operations = m.state.Operations[:last]
			delete(m.operationPositions, id)
			delete(m.unfinishedOperations, id)
			delete(m.state.operationReasons, id)
		}
	}
	for _, op := range ops {
		pos, exists := m.operationPositions[op.ID]
		if exists && (revision < pos.revision || !pos.priorGeneration && terminalStatus(m.state.Operations[pos.index].Status) && !terminalStatus(op.Status)) {
			// An ID lookup may already have seen the terminal checkpoint.
			continue
		}
		if reason := operationReason(op); reason != "" {
			m.state.operationReasons[op.ID] = reason
		} else {
			delete(m.state.operationReasons, op.ID)
		}
		if terminalStatus(op.Status) {
			delete(m.unfinishedOperations, op.ID)
		} else {
			m.unfinishedOperations[op.ID] = struct{}{}
		}
		// The embedded (non-gateway) analysis summarizes checkpoints before
		// their raw state is discarded. It never needs the display copy.
		m.recordAnalysisOperation(op)
		op = operation.Operation{ID: op.ID, Type: op.Type, ToolName: op.ToolName, Status: op.Status}
		if exists {
			m.state.Operations[pos.index] = op
		} else {
			pos.index = len(m.state.Operations)
			m.state.Operations = append(m.state.Operations, op)
		}
		pos.revision, pos.priorGeneration = revision, false
		m.operationPositions[op.ID] = pos
	}
}

// Mark direct canonical references as well as those found via rendered
// receipts. A control/status record can be in the retained tail even when
// the original call is outside it (or was never a chat row).
func (m *Model) markHistoryOperations(items []host.HistoryItem, after, before sessionstore.Sequence) {
	for _, item := range items {
		if item.Sequence <= after || before != 0 && item.Sequence >= before {
			continue
		}
		sessionstore.VisitOperationReferences(sessionstore.Item(item), func(id operation.ID) {
			if pos, ok := m.operationPositions[id]; ok && pos.historyReference < item.Sequence {
				pos.historyReference = item.Sequence
				m.operationPositions[id] = pos
			}
		})
	}
}

func (m *Model) recordAnalysisOperation(op operation.Operation) {
	if m.analysisFull {
		m.analysis.ObserveOperation(op)
		return
	}
	if m.operationAnalysis == nil {
		m.operationAnalysis = analysis.New(m.state.ID)
	}
	m.operationAnalysis.ObserveOperation(op)
}

func (m *Model) applyPage(ctx context.Context, r Reader, v host.View) error {
	var removed []operation.ID
	if reader, ok := r.(viewer.OperationReader); ok {
		m.mu.Lock()
		s := &m.state
		id := s.ID
		var unfinished []operation.ID
		if (v.Generation != s.Generation || v.Revision > s.Revision) && !pageHasFork(v, s.After) {
			unfinished = slices.Collect(maps.Keys(m.unfinishedOperations))
		}
		m.mu.Unlock()
		var err error
		removed, err = viewer.ResolvePageOperations(ctx, reader, id, unfinished, &v)
		if err != nil {
			return err
		}
	}
	return m.applyView(v, removed)
}

// Inspect can advance the global revision past Operation events without
// including their IDs in its page. Consume those events when the individual
// checkpoint hasn't already been superseded.
func (m *Model) observeOperation(e host.Event) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.Operation == nil || e.Generation != m.state.Generation {
		return false
	}
	p, known := m.operationPositions[e.Operation.ID]
	if e.Operation.ID == "" || known && !p.priorGeneration && (e.Revision <= p.revision || terminalStatus(m.state.Operations[p.index].Status) && !terminalStatus(e.Operation.Status)) {
		return false
	}
	m.mergeOperations(e.Revision, []operation.Operation{*e.Operation}, nil)
	m.state.Version++
	m.measureRoot()
	return true
}

func pageHasFork(v host.View, after sessionstore.Sequence) bool {
	for _, item := range v.History.Items {
		if item.Sequence > after && item.Kind == sessionstore.ItemFork {
			return true
		}
	}
	return false
}
