package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/orchestration"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func purposeKeys(e *purposeEditor, ks ...string) {
	for _, k := range ks {
		if strings.HasPrefix(k, ".") {
			e.key(Key{Name: k[1:]}, 32)
		} else {
			e.key(Key{Text: k}, 32)
		}
	}
}

func TestPurposeMatrixChooseSwapPermitAndRevoke(t *testing.T) {
	e := newEditorFixture(t)
	if e.picker.Matrix == nil {
		t.Fatal("matrix not visible")
	}
	purposeKeys(e, ".enter", ".right", ".enter", ".right", ".enter", ".down", ".down", ".down", ".enter")
	c := e.role().Candidates
	if len(c) != 2 || c[0].Effort != "high" || c[1].Provider != "claude-code" || c[1].AllowFallback || e.column != 1 {
		t.Fatalf("%+v", c)
	}
	purposeKeys(e, "b", ".enter")
	if c[1].AllowFallback {
		t.Fatal("default button granted permission")
	}
	purposeKeys(e, "b", ".down", ".enter")
	if !c[1].AllowFallback {
		t.Fatal("missing consent")
	}
	purposeKeys(e, ".enter", ".right", ".enter")
	if c[1].AllowFallback || c[1].Effort != "high" {
		t.Fatal("changed choice retained consent", c)
	}
	purposeKeys(e, "b", ".down", ".enter", "1")
	c = e.role().Candidates
	if c[0].Provider != "claude-code" || c[0].AllowFallback || c[1].AllowFallback || c[1].Provider != "openai-codex" {
		t.Fatal(c)
	}
	purposeKeys(e, ".right", "b", ".down", ".enter", ".enter", ".down", ".enter")
	if len(c) != 2 || c[1].Model != "m1" || c[1].AllowFallback {
		t.Fatal("replacement inherited consent", c)
	}
	purposeKeys(e, ".delete")
	if len(e.role().Candidates) != 1 || e.first().Provider != "claude-code" {
		t.Fatal(e.role())
	}
}

func TestPurposePatternsAndReviewComposition(t *testing.T) {
	e := newEditorFixture(t)
	purposeKeys(e, "p", ".down", ".enter")
	cfg := e.draft.Clone()
	for i, id := range []string{"main", "implementation-lead", "implementation", "difficulty-specialist", "difficulty-senior", "difficulty-expert", "review"} {
		if cfg.Purposes[i].ID != id {
			t.Fatal("unexpected row", i, cfg.Purposes[i].ID)
		}
	}
	if len(cfg.Reviews) != 3 || !slices.Equal(cfg.Reviews[2].Members, []string{"implementation-lead", "main", "difficulty-expert"}) || cfg.Validate() != nil {
		t.Fatal(cfg)
	}
	purposeKeys(e, "p", ".down", ".enter")
	if len(e.draft.Purposes) != len(cfg.Purposes) || len(e.draft.Reviews) != 3 {
		t.Fatal("pattern not idempotent")
	}
	purposeKeys(e, "p", ".down", ".down", ".enter", ".end")
	if p := e.role(); p.MaxActive != 8 || p.MaxPerParent != 2 || !slices.Equal(p.Parents, []string{"verification-lead"}) {
		t.Fatal(p)
	}
	purposeKeys(e, ".up", "x")
	if e.role().Disabled || e.message == "" {
		t.Fatal("disabled referenced parent")
	}
	purposeKeys(e, "l", ".enter", "3", ".enter", ".escape")
	if e.role().MaxActive != 3 {
		t.Fatal(e.role())
	}
	purposeKeys(e, "r", "a", "別動", ".enter", " ", ".down", " ", ".enter")
	if len(e.draft.Reviews) != 4 || !slices.Equal(e.draft.Reviews[3].Members, []string{"main", "implementation-lead"}) {
		t.Fatal(e.draft.Reviews)
	}
	purposeKeys(e, ".enter", " ", ".escape")
	if len(e.draft.Reviews[3].Members) != 2 {
		t.Fatal("cancel wrote through")
	}
	purposeKeys(e, "n", ".selectall", "差分", ".enter", ".enter")
	if e.draft.Reviews[3].Name != "差分" {
		t.Fatal(e.draft.Reviews)
	}
	purposeKeys(e, "x", ".down", ".enter", ".escape", "s")
	if len(e.draft.Reviews) != 3 || !strings.Contains(strings.Join(e.picker.Options, " "), "実装統括 ＋ 設計統括 ＋ 難件・超級") {
		t.Fatal(e.picker.Options)
	}
	purposeKeys(e, ".escape", ".escape", ".down", ".enter")
	if e.changed() || len(e.draft.Purposes) != 2 || len(e.draft.Reviews) != 0 {
		t.Fatal("discard failed", e.draft)
	}
}

func TestPurposeReviewOnlyChangePersists(t *testing.T) {
	e := newEditorFixture(t)
	updates := make(chan purposeUpdate, 1)
	e.updates = updates
	e.settings = func(ctx context.Context, gen string, defaults bool, c *orchestration.Config) (orchestration.Settings, error) {
		if c == nil || len(c.Reviews) != 1 || !slices.Equal(c.Reviews[0].Members, []string{"review"}) {
			return orchestration.Settings{}, errors.New("review missing")
		}
		return orchestration.Settings{Config: c.Clone()}, nil
	}
	purposeKeys(e, "r", "a", "Small", ".enter", ".down", " ", ".enter", ".escape", "s", ".enter")
	select {
	case u := <-updates:
		if u.err != nil {
			t.Fatal(u.err)
		}
		e.accept(u)
		if e.changed() || len(e.original.Config.Reviews) != 1 {
			t.Fatal(e.draft)
		}
	case <-t.Context().Done():
		t.Fatal("no save")
	}
}

func TestPurposeMainOnlyPermittedPreflightFallback(t *testing.T) {
	e := newEditorFixture(t)
	e.draft.Purposes[0].Candidates = []orchestration.Choice{{Provider: "p", Model: "A"}, {Provider: "u", Model: "skip"}, {Provider: "p", Model: "B", AllowFallback: true}, {Provider: "q", Model: "C", AllowFallback: true}}
	e.back.Revision = 9
	var calls []string
	unavailable := &UnavailableChoice{Err: errors.New("not in catalog")}
	failure := error(unavailable)
	e.selectMain = func(ctx context.Context, gen string, rev uint64, s sessionstore.RuntimeSelection) error {
		guard := FallbackRevision(ctx)
		if s.Model == "A" && guard != nil || s.Model != "A" && (guard == nil || *guard != e.draft.Revision) {
			t.Fatal("incorrect fallback revision", s, guard)
		}
		if rev != 9 || s.RequestID == "" {
			t.Fatal(s)
		}
		calls = append(calls, s.Model)
		if s.Model == "C" {
			return nil
		}
		return failure
	}
	if c, err := e.applyRankedMain(e.draft); err != nil || c.Model != "C" || !slices.Equal(calls, []string{"A", "B", "C"}) {
		t.Fatal(c, err, calls)
	}
	for _, err := range []error{errors.New("provider_unavailable"), errors.New("selection_changed"), context.Canceled} {
		calls = nil
		failure = err
		if _, got := e.applyRankedMain(e.draft); got != err || len(calls) != 1 {
			t.Fatal("uncertain request retried", got, calls)
		}
	}
}
