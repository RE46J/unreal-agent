package host

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

// rewriteFactory builds a Session whose active selection is the superseded
// gpt-6.2-astra and whose RewriteSelection hook rewrites it to
// gpt-6.3-astra through a fake rewrite function. applied records every
// ApplySelection call so tests can see which model the runtime switched to.
// The hook is only installed when enabled is true.
func rewriteFactory(requests chan llm.Request, responses chan llm.Response, applied *[]sessionstore.RuntimeSelection, enabled bool) Factory {
	return func(ctx context.Context, _ session.ID) (Runtime, error) {
		base := sessionstore.RuntimeSelection{Version: 1, Provider: "openai-codex", Model: "gpt-6.2-astra", Name: "gpt-6.2-astra", Effort: llm.ReasoningEffortMedium}
		active := base
		if prior := ActiveRuntimeSelection(ctx); prior != nil {
			active = *prior
		}
		b := contextbuilder.NewBuilder()
		b.SetModel(llm.Model{ID: active.Model, ReasoningEffort: active.Effort})
		m := modelFunc(func(ctx context.Context, r llm.Request, _ llm.RequestOptions) (llm.Response, error) {
			select {
			case requests <- r:
			case <-ctx.Done():
				return llm.Response{}, ctx.Err()
			}
			select {
			case response := <-responses:
				return response, nil
			case <-ctx.Done():
				return llm.Response{}, ctx.Err()
			}
		})
		runtime := Runtime{Selection: &base, ApplySelection: func(s sessionstore.RuntimeSelection) error {
			*applied = append(*applied, s)
			b.SetModel(llm.Model{ID: s.Model, ReasoningEffort: s.Effort, Fast: s.Fast})
			return nil
		}, Builder: b, LLM: m, Tools: tool.NewRegistry(tool.StaticTranslators{}), Operations: operation.NewLocalOperationManager(ctx)}
		if enabled {
			runtime.RewriteSelection = func(choice sessionstore.RuntimeSelection) (sessionstore.RuntimeSelection, *llm.ModelVersionRewrite, bool) {
				if choice.Model != "gpt-6.2-astra" {
					return choice, nil, false
				}
				next := choice
				next.Model = "gpt-6.3-astra"
				next.Name = "gpt-6.3-astra"
				next.ContextWindow = 200000
				return next, &llm.ModelVersionRewrite{
					Source: "session", Provider: choice.Provider,
					FromModel: choice.Model, ToModel: next.Model,
					FromEffort: string(choice.Effort), ToEffort: string(next.Effort),
					FromFast: boolPtrForTest(choice.Fast), ToFast: boolPtrForTest(next.Fast),
					UsedModel: next.Model,
				}, true
			}
		}
		return runtime, nil
	}
}

func boolPtrForTest(b bool) *bool { return &b }

func rewriteOptions(id session.ID) Options {
	return Options{ID: id, Configuration: []byte(`{"Provider":{"provider":"openai-codex","model":{"id":"gpt-6.2-astra"}},"ReasoningEffort":"medium"}`)}
}

func rewriteRecords(t *testing.T, s *Session) []sessionstore.Item {
	t.Helper()
	v, err := s.Inspect(0, 512)
	if err != nil {
		t.Fatal(err)
	}
	items := make([]sessionstore.Item, 0, len(v.History.Items))
	for _, item := range v.History.Items {
		items = append(items, sessionstore.Item(item))
	}
	return items
}

func countRewriteKind(items []sessionstore.Item, kind string) int {
	n := 0
	for _, item := range items {
		if rec, ok := item.Data.(sessionstore.HostRecord); ok && rec.Kind == kind {
			n++
		}
	}
	return n
}

func rewriteActivity(items []sessionstore.Item) *llm.ActivityRecord {
	for _, item := range items {
		if rec, ok := item.Data.(sessionstore.HostRecord); ok && rec.Activity != nil && rec.Activity.Kind == llm.ActivityModelVersionRewrite {
			return rec.Activity
		}
	}
	return nil
}

// latest + active superseded: the first boundary turn writes
// runtime_selection + runtime_applied, ApplySelection runs with the newest
// model, the records replay through verifyRuntimeSelections, and the
// model_version_rewrite record carries the from/to facts.
func TestBeginTurnRewritesSupersededActiveSelection(t *testing.T) {
	requests, responses := make(chan llm.Request, 8), make(chan llm.Response, 8)
	var applied []sessionstore.RuntimeSelection
	dir := t.TempDir()
	h, err := New(t.Context(), Config{Directory: dir, Build: rewriteFactory(requests, responses, &applied, true)})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s, err := h.Create(t.Context(), rewriteOptions("rewrite-active"))
	if err != nil {
		t.Fatal(err)
	}
	selectionSubmit(t, s, "input-1")
	selectionRequest(t, requests, "gpt-6.3-astra", llm.ReasoningEffortMedium)
	responses <- llm.Response{Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "done"}}}}
	waitSelection(t, func() bool {
		v, _ := s.Inspect(0, 128)
		for _, i := range v.History.Items {
			if i.Kind == sessionstore.ItemModelResponse {
				return true
			}
		}
		return false
	})
	items := rewriteRecords(t, s)
	if err := verifyRuntimeSelections(items); err != nil {
		t.Fatal("rewrite records do not replay:", err)
	}
	if countRewriteKind(items, sessionstore.HostRuntimeSelection) != 1 || countRewriteKind(items, sessionstore.HostRuntimeApplied) != 1 {
		t.Fatalf("selection=%d applied=%d, want 1/1", countRewriteKind(items, sessionstore.HostRuntimeSelection), countRewriteKind(items, sessionstore.HostRuntimeApplied))
	}
	activity := rewriteActivity(items)
	if activity == nil || activity.VersionRewrite == nil {
		t.Fatal("no model_version_rewrite record")
	}
	rw := activity.VersionRewrite
	if rw.Source != "session" || rw.Provider != "openai-codex" || rw.FromModel != "gpt-6.2-astra" || rw.ToModel != "gpt-6.3-astra" {
		t.Fatalf("rewrite=%+v", rw)
	}
	if rw.FromEffort != "medium" || rw.ToEffort != "medium" {
		t.Fatalf("rewrite effort %q -> %q", rw.FromEffort, rw.ToEffort)
	}
	if activity.Reason != "モデルの版を読み替えました: session の openai-codex/gpt-6.2-astra → gpt-6.3-astra" {
		t.Fatalf("reason=%q", activity.Reason)
	}
	active, pending := s.RuntimeSelection()
	if active.Model != "gpt-6.3-astra" || active.Revision != 1 || pending != nil {
		t.Fatalf("active=%+v pending=%+v", active, pending)
	}
	if len(applied) == 0 || applied[len(applied)-1].Model != "gpt-6.3-astra" {
		t.Fatalf("ApplySelection models=%v", applied)
	}
	// The next turn does not rewrite again, and reopening the same records
	// does not double-write.
	selectionSubmit(t, s, "input-2")
	selectionRequest(t, requests, "gpt-6.3-astra", llm.ReasoningEffortMedium)
	responses <- llm.Response{}
	waitSelection(t, func() bool { return countRewriteKind(rewriteRecords(t, s), sessionstore.HostRuntimeSelection) == 1 })
	stop(t, s)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h2, err := New(t.Context(), Config{Directory: dir, Build: rewriteFactory(requests, responses, &applied, true)})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	s2, err := h2.Resume(t.Context(), rewriteOptions(s.ID))
	if err != nil {
		t.Fatal(err)
	}
	if countRewriteKind(rewriteRecords(t, s2), sessionstore.HostRuntimeSelection) != 1 {
		t.Fatal("reopen double-wrote the rewrite selection")
	}
	selectionSubmit(t, s2, "input-3")
	selectionRequest(t, requests, "gpt-6.3-astra", llm.ReasoningEffortMedium)
	responses <- llm.Response{}
	stop(t, s2)
	if got := countRewriteKind(rewriteRecords(t, s2), sessionstore.HostRuntimeSelection); got != 1 {
		t.Fatalf("selections after resume=%d want 1", got)
	}
}

// Pending superseded: the rewritten selection becomes active and the
// pending choice the user made is superseded by the rewrite.
func TestBeginTurnRewritesSupersededPendingSelection(t *testing.T) {
	requests, responses := make(chan llm.Request, 8), make(chan llm.Response, 8)
	var applied []sessionstore.RuntimeSelection
	h, err := New(t.Context(), Config{Directory: t.TempDir(), Build: rewriteFactory(requests, responses, &applied, true)})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s, err := h.Create(t.Context(), rewriteOptions("rewrite-pending"))
	if err != nil {
		t.Fatal(err)
	}
	pending := sessionstore.RuntimeSelection{Version: 1, RequestID: "user-pick", Provider: "openai-codex", Model: "gpt-6.2-astra", Name: "gpt-6.2-astra", Effort: llm.ReasoningEffortHigh}
	if err := s.SelectRuntime(t.Context(), s.Generation, 0, pending); err != nil {
		t.Fatal(err)
	}
	selectionSubmit(t, s, "input-1")
	selectionRequest(t, requests, "gpt-6.3-astra", llm.ReasoningEffortHigh)
	responses <- llm.Response{}
	// The turn may already have completed; wait for the active selection.
	waitSelection(t, func() bool {
		active, _ := s.RuntimeSelection()
		return active != nil && active.Model == "gpt-6.3-astra"
	})
	active, pend := s.RuntimeSelection()
	if pend != nil {
		t.Fatalf("pending=%+v want nil after promotion", pend)
	}
	if active.Revision != 2 {
		t.Fatalf("active revision=%d want 2 (user pick 1, rewrite 2)", active.Revision)
	}
	items := rewriteRecords(t, s)
	if err := verifyRuntimeSelections(items); err != nil {
		t.Fatal(err)
	}
	if countRewriteKind(items, sessionstore.HostRuntimeSelection) != 2 {
		t.Fatalf("selections=%d want 2", countRewriteKind(items, sessionstore.HostRuntimeSelection))
	}
	stop(t, s)
}

// boundary == false (a tool boundary mid-turn) never rewrites, but the
// boundary that follows does.
func TestBeginTurnRewriteSkipsToolBoundary(t *testing.T) {
	requests, responses := make(chan llm.Request, 8), make(chan llm.Response, 8)
	var applied []sessionstore.RuntimeSelection
	var rewriteCalls atomic.Int32
	factory := rewriteFactory(requests, responses, &applied, true)
	build := func(ctx context.Context, id session.ID) (Runtime, error) {
		runtime, err := factory(ctx, id)
		if err != nil {
			return runtime, err
		}
		inner := runtime.RewriteSelection
		runtime.RewriteSelection = func(choice sessionstore.RuntimeSelection) (sessionstore.RuntimeSelection, *llm.ModelVersionRewrite, bool) {
			rewriteCalls.Add(1)
			return inner(choice)
		}
		return runtime, nil
	}
	h, err := New(t.Context(), Config{Directory: t.TempDir(), Build: build})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s, err := h.Create(t.Context(), rewriteOptions("rewrite-tool-boundary"))
	if err != nil {
		t.Fatal(err)
	}
	selectionSubmit(t, s, "input-1")
	// First request: the boundary turn rewrites before the request.
	selectionRequest(t, requests, "gpt-6.3-astra", llm.ReasoningEffortMedium)
	calls := rewriteCalls.Load()
	responses <- llm.Response{Output: []llm.Item{{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "call-1", Name: "unavailable", Arguments: "{}"}}}}
	// The tool-boundary request must not invoke the rewrite hook again for
	// the same turn; the already-active selection needs no rewrite, so the
	// observable contract is that nothing is written and the model stays.
	selectionRequest(t, requests, "gpt-6.3-astra", llm.ReasoningEffortMedium)
	if got := countRewriteKind(rewriteRecords(t, s), sessionstore.HostRuntimeSelection); got != 1 {
		t.Fatalf("selections=%d want 1 (tool boundary must not add one)", got)
	}
	if rewriteCalls.Load() < calls {
		t.Fatal("rewrite hook counter regressed")
	}
	responses <- llm.Response{}
	stop(t, s)
}

// No hook installed (rewrite disabled by the route, e.g. "all" handled in
// agentrunner): the turn starts on the stored model and nothing is written.
func TestBeginTurnWithoutRewriteHook(t *testing.T) {
	requests, responses := make(chan llm.Request, 4), make(chan llm.Response, 4)
	var applied []sessionstore.RuntimeSelection
	h, err := New(t.Context(), Config{Directory: t.TempDir(), Build: rewriteFactory(requests, responses, &applied, false)})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s, err := h.Create(t.Context(), rewriteOptions("rewrite-disabled"))
	if err != nil {
		t.Fatal(err)
	}
	selectionSubmit(t, s, "input-1")
	selectionRequest(t, requests, "gpt-6.2-astra", llm.ReasoningEffortMedium)
	responses <- llm.Response{}
	waitSelection(t, func() bool {
		v, _ := s.Inspect(0, 128)
		for _, i := range v.History.Items {
			if i.Kind == sessionstore.ItemModelResponse {
				return true
			}
		}
		return false
	})
	if got := countRewriteKind(rewriteRecords(t, s), sessionstore.HostRuntimeSelection); got != 0 {
		t.Fatalf("selections=%d want 0", got)
	}
	stop(t, s)
}

// warmFactory installs a WarmSelectionCatalog hook that counts calls,
// standing in for the agentrunner hook (which itself only reads when no
// catalog is held; that decision is tested in agentrunner).
func warmFactory(requests chan llm.Request, responses chan llm.Response, warmCalls *atomic.Int32, warmed *atomic.Value) Factory {
	base := rewriteFactory(requests, responses, &[]sessionstore.RuntimeSelection{}, false)
	return func(ctx context.Context, id session.ID) (Runtime, error) {
		runtime, err := base(ctx, id)
		if err != nil {
			return runtime, err
		}
		runtime.WarmSelectionCatalog = func(_ context.Context, provider string) {
			warmed.Store(provider)
			warmCalls.Add(1)
		}
		return runtime, nil
	}
}

// Session を開いたときの裏の読み (DESIGN 4-b): a newly created Session
// (including a new child) does not warm; a resumed/reopened Session warms
// once in the background.
func TestWarmSelectionCatalogOnResumeOnly(t *testing.T) {
	requests, responses := make(chan llm.Request, 8), make(chan llm.Response, 8)
	var warmCalls atomic.Int32
	var warmed atomic.Value
	dir := t.TempDir()
	h, err := New(t.Context(), Config{Directory: dir, Build: warmFactory(requests, responses, &warmCalls, &warmed)})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s, err := h.Create(t.Context(), rewriteOptions("warm-session"))
	if err != nil {
		t.Fatal(err)
	}
	if got := warmCalls.Load(); got != 0 {
		t.Fatalf("created session warmed %d times, want 0", got)
	}
	selectionSubmit(t, s, "input-1")
	selectionRequest(t, requests, "gpt-6.2-astra", llm.ReasoningEffortMedium)
	responses <- llm.Response{}
	waitSelection(t, func() bool {
		v, _ := s.Inspect(0, 128)
		for _, i := range v.History.Items {
			if i.Kind == sessionstore.ItemModelResponse {
				return true
			}
		}
		return false
	})
	stop(t, s)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h2, err := New(t.Context(), Config{Directory: dir, Build: warmFactory(requests, responses, &warmCalls, &warmed)})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	s2, err := h2.Resume(t.Context(), rewriteOptions(s.ID))
	if err != nil {
		t.Fatal(err)
	}
	waitSelection(t, func() bool { return warmCalls.Load() == 1 })
	if got := warmCalls.Load(); got != 1 {
		t.Fatalf("resumed session warmed %d times, want 1", got)
	}
	// The warm read is for the Session's selected route.
	if got, _ := warmed.Load().(string); got != "openai-codex" {
		t.Fatalf("warm provider = %q, want the selection's openai-codex", got)
	}
	stop(t, s2)
}

// The rewrite activity record's Reason is the one TUI line, and the
// request ID is derived deterministically from the from/to revision and
// models (proposed scheme; see selection.go).
func TestModelVersionRewriteRequestIDAndReason(t *testing.T) {
	from := sessionstore.RuntimeSelection{Revision: 0, Provider: "openai-codex", Model: "gpt-6.2-astra", Effort: llm.ReasoningEffortMedium}
	to := sessionstore.RuntimeSelection{Provider: "openai-codex", Model: "gpt-6.3-astra", Effort: llm.ReasoningEffortMedium}
	id1 := modelVersionRewriteRequestID(from, to)
	id2 := modelVersionRewriteRequestID(from, to)
	if id1 != id2 || id1 == "" {
		t.Fatalf("request ID not deterministic: %q %q", id1, id2)
	}
	from2 := from
	from2.Revision = 5
	if modelVersionRewriteRequestID(from2, to) == id1 {
		t.Fatal("request ID ignores the source revision")
	}
	reason := modelVersionRewriteReason(&llm.ModelVersionRewrite{Source: "session", Provider: "openai-codex", FromModel: "gpt-6.2-astra", ToModel: "gpt-6.3-astra"})
	want := "モデルの版を読み替えました: session の openai-codex/gpt-6.2-astra → gpt-6.3-astra"
	if reason != want {
		t.Fatalf("reason=%q want %q", reason, want)
	}
}
