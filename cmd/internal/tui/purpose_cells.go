package tui

import (
	"context"
	"errors"
	"slices"
	"uuid"

	"github.com/unreallabsai/unreal-agent/cmd/internal/orchestration"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// A negative acknowledgement from the selection endpoint, before a model
// change has been submitted. Transport errors must not authorise another call.
type UnavailableChoice struct{ Err error }

func (e *UnavailableChoice) Error() string { return e.Err.Error() }
func (e *UnavailableChoice) Unwrap() error { return e.Err }

type fallbackRevisionKey struct{}

// FallbackRevision marks an automatic selection request. Manual model
// selections and the user's first choice do not require a fallback grant.
func FallbackRevision(ctx context.Context) *uint64 {
	revision, ok := ctx.Value(fallbackRevisionKey{}).(uint64)
	if !ok {
		return nil
	}
	return &revision
}

func mainChoices(cfg orchestration.Config) []orchestration.Choice {
	for _, p := range cfg.Purposes {
		if p.ID == "main" {
			return p.Candidates
		}
	}
	return nil
}

func (e *purposeEditor) applyRankedMain(cfg orchestration.Config) (orchestration.Choice, error) {
	var last error
	var selected orchestration.Choice
	for i, c := range mainChoices(cfg) {
		if i != 0 && !c.AllowFallback {
			continue
		}
		if err := e.ctx.Err(); err != nil {
			return selected, err
		}
		sel := sessionstore.RuntimeSelection{Version: 1, RequestID: uuid.New().String(), Provider: c.Provider, Model: c.Model, Effort: c.Effort, Fast: c.Fast}
		selected = c
		ctx := e.ctx
		if i > 0 {
			ctx = context.WithValue(ctx, fallbackRevisionKey{}, cfg.Revision)
		}
		last = e.selectMain(ctx, e.generation, e.back.Revision, sel)
		var unavailable *UnavailableChoice
		if !errors.As(last, &unavailable) {
			break
		}
	}
	return selected, last
}
func automaticLabel(c orchestration.Choice) string {
	if c.AllowFallback {
		return "　自動切替可"
	}
	return ""
}

func (e *purposeEditor) matrixKey(k Key, key string) bool {
	p := e.role()
	n := len(p.Candidates)
	e.column = min(e.column, n)
	switch {
	case k.Name == "left":
		e.column = max(0, e.column-1)
	case k.Name == "right":
		e.column = min(n, e.column+1)
	case k.Name == "delete":
		if e.column < n {
			e.removeCandidate(e.column)
		}
	case key == "?":
		e.show("keys", 0)
	case key == "r":
		e.show("reviews", 0)
	case key == "p":
		e.show("pattern", 0)
	case key == "l":
		if p.Role == "main" {
			e.message = "メインには親と起動枠の設定はありません"
		} else {
			e.show("limits", 0)
		}
	case key == "b":
		if e.column == 0 || e.column >= n {
			e.message = "自動切替の許可は第2候補以降で設定できます"
			break
		}
		if p.Candidates[e.column].AllowFallback {
			p.Candidates[e.column].AllowFallback = false
			e.message = "自動切替の許可を解除しました"
		} else {
			e.show("permit", 0)
		}
	case len(key) == 1 && key[0] >= '1' && key[0] <= '9':
		if e.column == n {
			e.message = "Enter で先に候補を選択してください"
			break
		}
		c := p.Candidates[e.column]
		e.query = ""
		e.rows = nil
		selection := e.picker.Selection
		e.rebuild()
		for _, r := range e.rows {
			if r.id() == [2]string{c.Provider, c.Model} {
				e.place(r, int(key[0]-'0'))
				break
			}
		}
		e.picker.Selection = selection
	default:
		return false
	}
	return true
}

func (e *purposeEditor) removeCandidate(i int) {
	p := e.role()
	p.Candidates = slices.Delete(p.Candidates, i, i+1)
	if len(p.Candidates) > 0 {
		p.Candidates[0].AllowFallback = false
	}
	e.column = min(e.column, len(p.Candidates))
}

// Selecting a new model replaces exactly this cell. Ranking an existing
// model moves its complete choice so permissions never migrate by position.
func (e *purposeEditor) setCell(r candidateRow) bool {
	if e.rank(r) == e.column {
		return true
	}
	if r.offline {
		e.message = "この候補は現在利用できません"
		return false
	}
	p := e.role()
	if e.column == len(p.Candidates) {
		return e.place(r, e.column+1)
	}
	c := e.choice(r)
	if !r.model.AllowsEffort(c.Effort) {
		e.message = "この強度は利用できません"
		return false
	}
	c.AllowFallback = false
	p.Candidates[e.column] = c
	return true
}
func (e *purposeEditor) isParent(id string) bool {
	for _, p := range e.draft.Purposes {
		if slices.Contains(p.Parents, id) {
			return true
		}
	}
	return false
}
