package host

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func verifyRuntimeSelections(items []sessionstore.Item) error {
	var revision, active uint64
	var pending *sessionstore.RuntimeSelection
	for _, item := range items {
		if item.Kind == sessionstore.ItemFork {
			revision, active, pending = 0, 0, nil
		}
		if r, ok := item.Data.(sessionstore.HostRecord); ok {
			switch r.Kind {
			case sessionstore.HostRuntimeSelection:
				if r.Validate() != nil || r.Selection.Revision != revision+1 {
					return errors.New("invalid runtime selection history")
				}
				revision = r.Selection.Revision
				pending = r.Selection
			case sessionstore.HostRuntimeApplied:
				if r.Validate() != nil || pending == nil || *pending != *r.Selection {
					return errors.New("invalid runtime activation history")
				}
				active = r.Selection.Revision
				pending = nil
			}
		}
		if turn, ok := item.Data.(session.Turn); ok && turn.RuntimeRevision != active {
			return errors.New("turn runtime revision does not match canonical activation")
		}
	}
	return nil
}

type newSessionKey struct{}

// IsNewSession exposes only the creation boundary to the runtime factory.
// Resumed canonical selections must not be refreshed from changing catalogs.
func IsNewSession(ctx context.Context) bool {
	created, _ := ctx.Value(newSessionKey{}).(bool)
	return created
}

// ActiveRuntimeSelection lets a factory replay the applied selection without
// relaxing validation of the immutable creation configuration.
func ActiveRuntimeSelection(ctx context.Context) *sessionstore.RuntimeSelection {
	s, ok := ctx.Value(sessionContextKey{}).(*Session)
	if !ok {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.selection == nil {
		return nil
	}
	copy := *s.selection
	return &copy
}
func (s *Session) RuntimeSelection() (active, pending *sessionstore.RuntimeSelection) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.selection != nil {
		copy := *s.selection
		active = &copy
	}
	if s.pendingSelection != nil {
		copy := *s.pendingSelection
		pending = &copy
	}
	return
}

// SelectRuntime persists an idempotent, optimistic-concurrency intent and
// wakes the Coordinator to check any usage-limit wait.
func (s *Session) SelectRuntime(ctx context.Context, generation string, expected uint64, choice sessionstore.RuntimeSelection) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if generation != s.Generation {
		return ErrStaleGeneration
	}
	if choice.Validate() != nil || choice.RequestID == "" {
		return errors.New("invalid runtime selection")
	}
	if s.validateSelection != nil {
		if err := s.validateSelection(choice); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unload, err := s.loadStopped(ctx)
	if err != nil {
		return err
	}
	defer unload()
	if !s.running {
		// The executing runtime has released its writer. A stopped selection
		// owns that same lease for its one append; it must not write alongside
		// another Host or against history changed since this projection.
		writer, err := s.store.AcquireWriter(s.ID)
		if err != nil {
			return err
		}
		defer writer.Close()
		if s.stoppedSize != 0 {
			if err = s.verifyStoppedWrite(ctx); err != nil {
				return err
			}
			defer s.finishStoppedWrite(ctx)
		} else {
			page, err := s.store.Items(ctx, s.ID, s.lastItem, 1)
			if err != nil {
				return err
			}
			if len(page.Items) > 0 || page.NextAfter != s.lastItem {
				return ErrConflict
			}
		}
	}
	if !s.canSelect || s.selection == nil || s.validateSelection == nil && choice.Provider != s.selection.Provider {
		return errors.New("runtime switching unavailable")
	}
	if seq := s.selectionRequests[choice.RequestID]; seq != 0 {
		history := sessionHistory{Session: s}
		defer history.close()
		item, err := history.itemAt(ctx, seq)
		if err != nil {
			return err
		}
		old := *item.Data.(sessionstore.HostRecord).Selection
		choice.Revision = old.Revision
		if choice == old {
			return nil
		}
		return ErrConflict
	}
	revision := s.selection.Revision
	if s.pendingSelection != nil {
		revision = s.pendingSelection.Revision
	}
	if expected != revision || revision == ^uint64(0) {
		return ErrConflict
	}
	choice.Revision = revision + 1
	return s.appendSelectionLocked(ctx, choice)
}

// appendSelectionLocked writes one runtime_selection for choice (whose
// Revision the caller has already bumped) through the recorded append, and
// advances the in-memory pending projection exactly as the store observer
// would: selectionRequests records the RequestID at the item's real
// Sequence, and pendingSelection holds the new choice. The caller must
// hold s.mu. Shared by SelectRuntime and the turn-boundary rewrite in
// beginTurn.
func (s *Session) appendSelectionLocked(ctx context.Context, choice sessionstore.RuntimeSelection) error {
	item, err := s.store.AppendHostRecordRecorded(ctx, s.ID, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostRuntimeSelection, Selection: &choice})
	if err != nil {
		return err
	}
	if s.selectionRequests == nil {
		s.selectionRequests = make(map[string]sessionstore.Sequence)
	}
	s.selectionRequests[choice.RequestID] = item.Sequence
	pending := choice
	s.pendingSelection = &pending
	select {
	case s.selectionChanged <- struct{}{}:
	default:
	}
	return nil
}

func (s *Session) beginTurn(ctx context.Context, boundary bool) (uint64, error) {
	s.mu.Lock()
	if s.runtime.ApplySelection == nil || s.selection == nil {
		s.mu.Unlock()
		return 0, nil
	}
	if boundary && s.runtime.RewriteSelection != nil {
		// Job 4, DESIGN section 4-b: at a turn boundary only, rewrite the
		// selection about to be promoted (pending, else active) when its
		// model is a superseded version, through the same records /model
		// uses. The rewrite hook reads only the catalog already held; it
		// never reads a fresh one, and a tool boundary (boundary == false)
		// never rewrites. A record failure logs and keeps the old path:
		// the turn still starts on the pre-rewrite choice.
		var candidate sessionstore.RuntimeSelection
		if s.pendingSelection != nil {
			candidate = *s.pendingSelection
		} else {
			candidate = *s.selection
		}
		if next, rewrite, ok := s.runtime.RewriteSelection(candidate); ok && rewrite != nil {
			oldRevision := candidate.Revision
			next.Revision = oldRevision + 1
			next.RequestID = modelVersionRewriteRequestID(candidate, next)
			if err := s.rewriteSelectionAtBoundary(ctx, next, rewrite); err != nil {
				slog.Warn("model version rewrite not recorded; turn continues on the previous selection", "session", s.ID, "error", err)
			}
		}
	}
	if boundary && s.pendingSelection != nil {
		choice := *s.pendingSelection
		// Commit activation before effects. A crash here replays the activation
		// before the next model request; no old turn is rewritten.
		if err := s.store.AppendHostRecord(ctx, s.ID, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostRuntimeApplied, Selection: &choice}); err != nil {
			s.mu.Unlock()
			return 0, err
		}
	}
	choice := *s.selection
	s.mu.Unlock()
	if err := s.runtime.ApplySelection(choice); err != nil {
		return 0, err
	}
	return choice.Revision, nil
}

// rewriteSelectionAtBoundary records one boundary rewrite while s.mu is held:
// the runtime_selection for next, then the model_version_rewrite activity on
// this Session, then the runtime_applied activation, so a crash between the
// selection and the activation replays exactly like a /model switch whose
// activation was still pending. The observer advances pending/active under
// the same lock, so the applied record and the ApplySelection that follows
// see the rewritten choice. Any failure leaves the pre-rewrite pointer state
// untouched for the caller, which logs and continues with the old choice;
// an already-written selection record still replays correctly on resume.
func (s *Session) rewriteSelectionAtBoundary(ctx context.Context, next sessionstore.RuntimeSelection, rewrite *llm.ModelVersionRewrite) error {
	if err := s.appendSelectionLocked(ctx, next); err != nil {
		return err
	}
	activity := llm.ActivityRecord{
		Kind:           llm.ActivityModelVersionRewrite,
		StartedAt:      time.Now().UTC(),
		Provider:       rewrite.Provider,
		Model:          rewrite.ToModel,
		Effort:         rewrite.ToEffort,
		Reason:         modelVersionRewriteReason(rewrite),
		VersionRewrite: rewrite,
	}
	if err := s.store.AppendHostRecord(ctx, s.ID, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity, Activity: &activity}); err != nil {
		return err
	}
	choice := next
	return s.store.AppendHostRecord(ctx, s.ID, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostRuntimeApplied, Selection: &choice})
}

// modelVersionRewriteRequestID derives the idempotency key for one boundary
// rewrite from the rewritten choice and the revision it supersedes, so the
// same rewrite (candidate revision, from/to model, effort, fast) always
// produces the same RequestID and can never be written twice. Deterministic
// per rewrite, not random.
// 未決 (open): the exact RequestID scheme. This derivation is a proposal for
// the coordinator to confirm; it satisfies the brief's "前後と元の Revision
// から決まる値" wording.
func modelVersionRewriteRequestID(from, to sessionstore.RuntimeSelection) string {
	return fmt.Sprintf("model-version-rewrite:%d:%s:%s:%s:%s:%t", from.Revision, from.Model, to.Model, to.Effort, from.Provider, to.Fast)
}

// modelVersionRewriteReason renders the one-line TUI notice from the recorded
// rewrite (DESIGN 4-b). It mirrors the child-start line shape:
// 「モデルの版を読み替えました: session の openai-codex/gpt-6.2-astra → gpt-6.3-astra」.
func modelVersionRewriteReason(rewrite *llm.ModelVersionRewrite) string {
	source := rewrite.Source
	if source == "" {
		source = "session"
	}
	if rewrite.Provider != "" {
		return fmt.Sprintf("モデルの版を読み替えました: %s の %s/%s → %s", source, rewrite.Provider, viewerSafe(rewrite.FromModel), viewerSafe(rewrite.ToModel))
	}
	return fmt.Sprintf("モデルの版を読み替えました: %s の %s → %s", source, viewerSafe(rewrite.FromModel), viewerSafe(rewrite.ToModel))
}

func viewerSafe(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
}
