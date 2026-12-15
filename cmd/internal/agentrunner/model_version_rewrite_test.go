package agentrunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func rewriteTestModel(id string, efforts []llm.ReasoningEffort, def llm.ReasoningEffort, fast bool) modelcatalog.Model {
	fastPtr := &fast
	return modelcatalog.Model{ID: id, Name: id, Efforts: efforts, DefaultEffort: def, FastMode: fastPtr, ContextWindow: 200000}
}

func rewriteTestCatalog() modelcatalog.Catalog {
	return modelcatalog.Catalog{Available: true, Models: []modelcatalog.Model{
		rewriteTestModel("gpt-6.3-astra", []llm.ReasoningEffort{"medium", "low"}, "medium", true),
		rewriteTestModel("gpt-6.2-astra", []llm.ReasoningEffort{"medium", "high"}, "medium", true),
	}}
}

// countingCatalogs builds a RuntimeConfig whose catalog read for
// openai-codex is counted, so tests can prove a boundary rewrite never
// reads a fresh catalog.
func countingRewriteConfig(t *testing.T, versionsPath string, reads *atomic.Int32, catalog modelcatalog.Catalog) RuntimeConfig {
	t.Helper()
	identity := RuntimeIdentity{Version: 1, Provider: provider.Selection{Version: 1, Provider: "openai-codex", Model: provider.Model{ID: "gpt-6.2-astra"}}, ReasoningEffort: "medium", Workspace: t.TempDir()}
	return RuntimeConfig{
		Identity:      identity,
		ModelVersions: NewModelVersionFilter(versionsPath),
		Catalogs: map[string]func(context.Context) (modelcatalog.Catalog, error){
			"openai-codex": func(context.Context) (modelcatalog.Catalog, error) {
				reads.Add(1)
				return catalog, nil
			},
		},
	}
}

func rewriteChoice() sessionstore.RuntimeSelection {
	return sessionstore.RuntimeSelection{Version: 1, Revision: 3, RequestID: "earlier", Provider: "openai-codex", Model: "gpt-6.2-astra", Name: "gpt-6.2-astra", Effort: "medium", ContextWindow: 128000}
}

// Latest + held catalog with the newest version: the selection rewrites to
// the newest model through /model-shaped binding, and no fresh catalog is
// read for the rewrite itself.
func TestRewriteSelectionToLatestUsesHeldCatalogOnly(t *testing.T) {
	var reads atomic.Int32
	path := filepath.Join(t.TempDir(), "model-versions.json")
	cfg := countingRewriteConfig(t, path, &reads, rewriteTestCatalog())
	if _, err := cfg.Catalog(context.Background(), "openai-codex"); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 1 {
		t.Fatalf("setup reads=%d", reads.Load())
	}
	choice := rewriteChoice()
	next, rewrite, ok := cfg.RewriteSelectionToLatest(choice)
	if !ok || rewrite == nil {
		t.Fatalf("rewrite ok=%v rewrite=%+v", ok, rewrite)
	}
	if reads.Load() != 1 {
		t.Fatalf("rewrite read a fresh catalog: reads=%d", reads.Load())
	}
	if next.Model != "gpt-6.3-astra" || next.Name != "gpt-6.3-astra" || next.ContextWindow != 200000 {
		t.Fatalf("next=%+v", next)
	}
	if next.Binding == "" {
		t.Fatal("rewrite did not bind like /model")
	}
	if next.Effort != "medium" {
		t.Fatalf("effort not carried over: %q", next.Effort)
	}
	if !next.Fast {
		// choice.Fast was false; carried false is also acceptable here,
		// the fast-carry case is covered below.
	}
	if rewrite.Source != "session" || rewrite.Provider != "openai-codex" || rewrite.FromModel != "gpt-6.2-astra" || rewrite.ToModel != "gpt-6.3-astra" {
		t.Fatalf("rewrite=%+v", rewrite)
	}
	if rewrite.FromEffort != "medium" || rewrite.ToEffort != "medium" || rewrite.FromFast == nil || *rewrite.FromFast || rewrite.ToFast == nil || *rewrite.ToFast {
		t.Fatalf("rewrite effort/fast=%+v", rewrite)
	}
	// The rewritten selection is not superseded again.
	if _, _, ok := cfg.RewriteSelectionToLatest(next); ok {
		t.Fatal("newest selection rewritten again")
	}
}

// No held catalog: nothing rewrites and no catalog is read.
func TestRewriteSelectionToLatestWithoutHeldCatalog(t *testing.T) {
	var reads atomic.Int32
	cfg := countingRewriteConfig(t, filepath.Join(t.TempDir(), "model-versions.json"), &reads, rewriteTestCatalog())
	choice := rewriteChoice()
	got, rewrite, ok := cfg.RewriteSelectionToLatest(choice)
	if ok || rewrite != nil || got != choice {
		t.Fatalf("ok=%v rewrite=%+v got=%+v", ok, rewrite, got)
	}
	if reads.Load() != 0 {
		t.Fatalf("reads=%d, want 0 (turn start must not read)", reads.Load())
	}
}

// The "all" setting never rewrites, even with a held catalog that records
// the superseded model.
func TestRewriteSelectionToLatestAllSetting(t *testing.T) {
	var reads atomic.Int32
	path := filepath.Join(t.TempDir(), "model-versions.json")
	if err := os.WriteFile(path, []byte(`{"Version":1,"Models":"all"}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := countingRewriteConfig(t, path, &reads, rewriteTestCatalog())
	if _, err := cfg.Catalog(context.Background(), "openai-codex"); err != nil {
		t.Fatal(err)
	}
	choice := rewriteChoice()
	got, rewrite, ok := cfg.RewriteSelectionToLatest(choice)
	if ok || rewrite != nil || got != choice {
		t.Fatalf("all rewrote: ok=%v rewrite=%+v", ok, rewrite)
	}
}

// Effort the newest model does not allow falls back to its DefaultEffort;
// fast the newest model does not allow becomes false. Allowed effort/fast
// carry over.
func TestRewriteSelectionToLatestEffortAndFastFallback(t *testing.T) {
	var reads atomic.Int32
	cfg := countingRewriteConfig(t, filepath.Join(t.TempDir(), "model-versions.json"), &reads, rewriteTestCatalog())
	if _, err := cfg.Catalog(context.Background(), "openai-codex"); err != nil {
		t.Fatal(err)
	}
	choice := rewriteChoice()
	choice.Effort = "high" // newest allows only medium/low
	choice.Fast = true     // newest allows fast
	next, rewrite, ok := cfg.RewriteSelectionToLatest(choice)
	if !ok {
		t.Fatal("no rewrite")
	}
	if next.Effort != "medium" {
		t.Fatalf("effort=%q want default medium", next.Effort)
	}
	if !next.Fast {
		t.Fatal("fast allowed by newest but dropped")
	}
	if rewrite.FromEffort != "high" || rewrite.ToEffort != "medium" || *rewrite.FromFast != true || *rewrite.ToFast != true {
		t.Fatalf("rewrite=%+v", rewrite)
	}

	// Fast not allowed by the newest model.
	noFast := rewriteTestCatalog()
	noFast.Models[0].FastMode = nil
	var reads2 atomic.Int32
	cfg2 := countingRewriteConfig(t, filepath.Join(t.TempDir(), "model-versions.json"), &reads2, noFast)
	if _, err := cfg2.Catalog(context.Background(), "openai-codex"); err != nil {
		t.Fatal(err)
	}
	choice2 := rewriteChoice()
	choice2.Fast = true
	next2, rewrite2, ok := cfg2.RewriteSelectionToLatest(choice2)
	if !ok || next2.Fast {
		t.Fatalf("fast fallback: ok=%v next=%+v", ok, next2)
	}
	if !*rewrite2.FromFast || *rewrite2.ToFast {
		t.Fatalf("rewrite fast=%+v", rewrite2)
	}
}

// A selection naming an alias's ResolvedModel (wire ID) rewrites through
// the ResolvedModel match, like FindSelection. The held catalog here was
// handed out under "all" (so the alias row survives) and the file was then
// switched back to latest, which is the state LastCatalog can hold.
func TestRewriteSelectionToLatestResolvedModelMatch(t *testing.T) {
	var reads atomic.Int32
	path := filepath.Join(t.TempDir(), "model-versions.json")
	if err := os.WriteFile(path, []byte(`{"Version":1,"Models":"all"}`), 0600); err != nil {
		t.Fatal(err)
	}
	catalog := modelcatalog.Catalog{Available: true, Models: []modelcatalog.Model{
		rewriteTestModel("gpt-6.3-astra", []llm.ReasoningEffort{"medium"}, "medium", true),
		{ID: "gpt-6.2-astra", Name: "gpt-6.2-astra", ResolvedModel: "gpt-6.2-astra-wire", Efforts: []llm.ReasoningEffort{"medium"}, DefaultEffort: "medium", ContextWindow: 128000},
	}}
	cfg := countingRewriteConfig(t, path, &reads, catalog)
	if _, err := cfg.Catalog(context.Background(), "openai-codex"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"Version":1,"Models":"latest"}`), 0600); err != nil {
		t.Fatal(err)
	}
	choice := rewriteChoice()
	choice.Model = "gpt-6.2-astra-wire"
	next, rewrite, ok := cfg.RewriteSelectionToLatest(choice)
	if !ok || next.Model != "gpt-6.3-astra" {
		t.Fatalf("resolved match: ok=%v next=%+v rewrite=%+v", ok, next, rewrite)
	}
	if rewrite.FromModel != "gpt-6.2-astra-wire" {
		t.Fatalf("rewrite=%+v", rewrite)
	}
}

// When the held catalog is updated with a newer version, the next rewrite
// (a later boundary turn) moves to that version.
func TestRewriteSelectionToLatestAfterCatalogUpdate(t *testing.T) {
	var reads atomic.Int32
	cfg := countingRewriteConfig(t, filepath.Join(t.TempDir(), "model-versions.json"), &reads, rewriteTestCatalog())
	ctx := context.Background()
	if _, err := cfg.Catalog(ctx, "openai-codex"); err != nil {
		t.Fatal(err)
	}
	next, _, ok := cfg.RewriteSelectionToLatest(rewriteChoice())
	if !ok || next.Model != "gpt-6.3-astra" {
		t.Fatalf("first rewrite: ok=%v next=%+v", ok, next)
	}
	updated := modelcatalog.Catalog{Available: true, Models: []modelcatalog.Model{
		rewriteTestModel("gpt-6.4-astra", []llm.ReasoningEffort{"medium"}, "medium", true),
		rewriteTestModel("gpt-6.3-astra", []llm.ReasoningEffort{"medium", "low"}, "medium", true),
		rewriteTestModel("gpt-6.2-astra", []llm.ReasoningEffort{"medium", "high"}, "medium", true),
	}}
	cfg.Catalogs["openai-codex"] = func(context.Context) (modelcatalog.Catalog, error) {
		reads.Add(1)
		return updated, nil
	}
	if _, err := cfg.Catalog(ctx, "openai-codex"); err != nil {
		t.Fatal(err)
	}
	next2, rewrite2, ok := cfg.RewriteSelectionToLatest(next)
	if !ok || next2.Model != "gpt-6.4-astra" || rewrite2.FromModel != "gpt-6.3-astra" {
		t.Fatalf("second rewrite: ok=%v next=%+v rewrite=%+v", ok, next2, rewrite2)
	}
}

// WarmSelectionCatalog: reads once when nothing is held, skips when held,
// skips under "all", and logs (never panics/raises) on a read failure.
func TestWarmSelectionCatalog(t *testing.T) {
	ctx := context.Background()
	var reads atomic.Int32
	cfg := countingRewriteConfig(t, filepath.Join(t.TempDir(), "model-versions.json"), &reads, rewriteTestCatalog())
	cfg.WarmSelectionCatalog(ctx, "openai-codex")
	if reads.Load() != 1 {
		t.Fatalf("warm reads=%d want 1", reads.Load())
	}
	if _, held := cfg.LastCatalog("openai-codex"); !held {
		t.Fatal("warm did not hold the catalog")
	}
	cfg.WarmSelectionCatalog(ctx, "openai-codex")
	if reads.Load() != 1 {
		t.Fatalf("warm with held catalog read again: reads=%d", reads.Load())
	}

	var allReads atomic.Int32
	allPath := filepath.Join(t.TempDir(), "model-versions.json")
	if err := os.WriteFile(allPath, []byte(`{"Version":1,"Models":"all"}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfgAll := countingRewriteConfig(t, allPath, &allReads, rewriteTestCatalog())
	cfgAll.WarmSelectionCatalog(ctx, "openai-codex")
	if allReads.Load() != 0 {
		t.Fatalf("all warm reads=%d want 0", allReads.Load())
	}

	var failReads atomic.Int32
	cfgFail := countingRewriteConfig(t, filepath.Join(t.TempDir(), "model-versions.json"), &failReads, rewriteTestCatalog())
	cfgFail.Catalogs["openai-codex"] = func(context.Context) (modelcatalog.Catalog, error) {
		failReads.Add(1)
		return modelcatalog.Catalog{}, errors.New("catalog down")
	}
	cfgFail.WarmSelectionCatalog(ctx, "openai-codex") // must not panic or block
	if failReads.Load() != 1 {
		t.Fatalf("failing warm reads=%d want 1", failReads.Load())
	}
}
