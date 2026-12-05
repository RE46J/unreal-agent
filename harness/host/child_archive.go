package host

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"log/slog"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
	"github.com/unreallabsai/unreal-agent/harness/subagent/reporting"
)

// This projection deliberately contains only canonical lineage and control
// fields. Host owns storage lifecycle; subagent owns execution and full plans.
type archivePlan struct {
	Version  uint32
	Action   string
	ParentID session.ID
	ChildID  session.ID
	Handle   operation.ID
	Request  string
}

func childArchivePlan(op operation.Operation) (archivePlan, bool) {
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return archivePlan{}, false
	}
	return decodeArchivePlan(state.Plan)
}

func decodeArchivePlan(plan operation.RemoteJobPlan) (archivePlan, bool) {
	var p archivePlan
	ok := plan.Type == "subagent" && plan.Version == 1 && json.Unmarshal(plan.Data, &p) == nil && p.Version == 1
	return p, ok
}

// Parent messages carry a canonical kind, never a prose heuristic. A decision
// message remains unanswered until a reply is committed in that child. Approval
// requests are tracked by the start handle's canonical Approvals instead.
// Replay uses the first durable answer intent and the child's receipt, so an old
// receipt cannot answer a later question merely by appearing later on disk.
type childArchiveProjection struct {
	seen      map[operation.ID]bool
	pending   map[operation.ID][]operation.ID
	starts    map[operation.ID]archiveStart
	approvals map[operation.ID]archivePlan
}

type archiveStart struct {
	plan      archivePlan
	status    operation.Status
	approvals []string
}

func (a *childArchiveProjection) observeItem(item sessionstore.Item) {
	answer := func(op operation.Operation) {
		if op.Type != operation.TypeRemoteJob || a.seen[op.ID] {
			return
		}
		if a.seen == nil {
			a.seen = make(map[operation.ID]bool)
		}
		a.seen[op.ID] = true
		p, ok := childArchivePlan(op)
		if ok && p.Action == "send" {
			if _, waiting := a.pending[p.Handle]; waiting {
				a.pending[p.Handle] = append(a.pending[p.Handle], op.ID)
			}
		}
	}
	switch value := item.Data.(type) {
	case inbox.Input:
		if peer, err := value.DecodePeerMessage(); err == nil && peer.Kind == "message" && !strings.HasPrefix(string(value.ID), "approval:") && peer.Sender == string(identity.ChildID(session.ID(peer.Target), operation.ID(peer.Handle))) {
			if a.pending == nil {
				a.pending = make(map[operation.ID][]operation.ID)
			}
			a.pending[operation.ID(peer.Handle)] = nil
		}
		if op, err := sessionstore.DecodeOperationIntent(value); err == nil {
			answer(op)
		}
	case sessionstore.ToolCallStatus:
		for _, op := range value.Operations {
			answer(op)
		}
	case sessionstore.Fork:
		*a = childArchiveProjection{}
	}
}

func (a *childArchiveProjection) observeOperation(op operation.Operation) {
	delete(a.starts, op.ID)
	delete(a.approvals, op.ID)
	if !terminal(op.Status) || op.Type != operation.TypeRemoteJob {
		return
	}
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return
	}
	p, ok := decodeArchivePlan(state.Plan)
	if !ok {
		return
	}
	switch p.Action {
	case "start":
		var handle struct{ Approvals []struct{ ID string } }
		if len(state.Handle) > 0 && json.Unmarshal(state.Handle, &handle) != nil {
			return
		}
		start := archiveStart{plan: p, status: op.Status}
		for _, approval := range handle.Approvals {
			start.approvals = append(start.approvals, approval.ID)
		}
		if a.starts == nil {
			a.starts = make(map[operation.ID]archiveStart)
		}
		a.starts[op.ID] = start
	case "approve":
		if op.Status == operation.StatusCompleted {
			if a.approvals == nil {
				a.approvals = make(map[operation.ID]archivePlan)
			}
			a.approvals[op.ID] = p
		}
	}
}

// Caller holds the parent's writer ownership and stable canonical projection.
// retry is true only for eligible children whose executor has not drained yet.
func (a *childArchiveProjection) archiveSettledChildren(ctx context.Context, store *localfile.Store, parent session.ID, reports *reporting.AnalysisIndex, archived map[operation.ID]bool) (retry bool, result error) {
	for id, start := range a.starts {
		p := start.plan
		if archived[id] || !reports.Has(id) || p.ParentID != parent {
			continue
		}
		child := identity.ChildID(parent, id)
		if p.ChildID != "" && p.ChildID != child {
			continue
		}
		if entry, err := store.ArchiveIndex(child); err == nil && !entry.Pending {
			archived[id] = true
			continue
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			result = errors.Join(result, err)
			continue
		}
		if len(start.approvals) > 0 {
			unanswered := make(map[string]bool, len(start.approvals))
			for _, approval := range start.approvals {
				unanswered[approval] = true
			}
			for _, p := range a.approvals {
				if p.ParentID == parent && p.Handle == id {
					delete(unanswered, p.Request)
				}
			}
			if len(unanswered) > 0 {
				continue
			}
		}
		if answers, waiting := a.pending[id]; waiting {
			if len(answers) == 0 {
				continue
			}
			_, childItems, _, err := store.ReadSnapshot(ctx, child)
			if err != nil {
				result = errors.Join(result, err)
				continue
			}
			delivered := false
			for _, item := range childItems {
				input, ok := item.Data.(inbox.Input)
				if !ok {
					continue
				}
				peer, err := input.DecodePeerMessage()
				if err != nil || peer.Kind != "message" || peer.Sender != string(parent) || peer.Target != string(child) || peer.Handle != string(id) {
					continue
				}
				for _, answer := range answers {
					delivered = delivered || input.ID == inbox.ID("send:"+string(answer))
				}
			}
			if !delivered {
				continue
			}
		}
		moved, err := store.ArchiveChild(ctx, localfile.ArchiveEntry{ChildID: child, ParentID: parent, OperationID: id, Status: start.status})
		if errors.Is(err, fs.ErrNotExist) {
			continue // A rejected/failed start can have no child record.
		}
		result = errors.Join(result, err)
		if moved {
			archived[id] = true
		} else if err == nil {
			retry = true
		}
	}
	return retry, result
}

func (s *Session) wakeChildArchive() {
	select {
	case s.archiveWake <- struct{}{}:
	default:
	}
}

func (s *Session) archiveChildren(ctx context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.archivedChildren == nil {
		s.archivedChildren = make(map[operation.ID]bool)
	}
	retry, err := s.childArchive.archiveSettledChildren(ctx, s.store, s.ID, &s.childReports, s.archivedChildren)
	if err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "archive settled children", "session", s.ID, "error", err)
	}
	return retry
}

// Coalesce canonical changes. A bounded observation interval is only for lease
// release (not an age threshold); no eligible child waits for another restart.
func (s *Session) archiveLoop(ctx context.Context) {
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.archiveWake:
		case <-retry:
		}
		retry = nil
		if s.archiveChildren(ctx) {
			retry = time.After(time.Second)
		}
	}
}

func archiveStoppedChildren(ctx context.Context, store *localfile.Store, parent session.ID) error {
	_, err := archiveStoppedParent(ctx, store, parent)
	return err
}

func archiveStoppedParent(ctx context.Context, store *localfile.Store, parent session.ID) (bool, error) {
	_, items, operations, err := store.ReadSnapshot(ctx, parent)
	if err != nil {
		return false, err
	}
	var reports reporting.AnalysisIndex
	var archive childArchiveProjection
	for _, item := range items {
		reports.ObserveItem(item)
		archive.observeItem(item)
	}
	for _, op := range operations {
		reports.ObserveOperation(op)
		archive.observeOperation(op)
	}
	return archive.archiveSettledChildren(ctx, store, parent, &reports, make(map[operation.ID]bool))
}

// A stopped parent has no Session loop to observe its child's lease release.
// Retry only parents with otherwise eligible children; do not scan the archive
// or resume a stopped runtime. Reacquire ownership before each canonical read.
func (h *Host) retryStoppedArchive(parent session.ID) {
	h.maintenance.start(func(ctx context.Context) {
		store, err := localfile.New(h.config.Directory)
		if err != nil {
			slog.WarnContext(ctx, "open stopped child archive", "session", parent, "error", err)
			return
		}
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			lease, err := store.AcquireWriter(parent)
			if errors.Is(err, localfile.ErrWriterOwned) {
				continue
			}
			if err != nil {
				slog.WarnContext(ctx, "own stopped child archive", "session", parent, "error", err)
				return
			}
			retry, err := archiveStoppedParent(ctx, store, parent)
			err = errors.Join(err, lease.Close())
			if err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "archive stopped children", "session", parent, "error", err)
			}
			if !retry || err != nil {
				return
			}
		}
	})
}
