package agentrunner

import (
	"context"
	"log/slog"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// boolPtrOrNil builds the FromFast/ToFast payload pointers for a
// ModelVersionRewrite (mirrors the child-start notes in cmd/unreal-agent).
func boolPtrOrNil(b bool) *bool { return &b }

// RewriteSelectionToLatest rewrites a Session selection whose model is a
// superseded version to the newest version, for Job 4 DESIGN section 4-b.
// It is the host.Runtime.RewriteSelection hook the agentrunner factory
// installs: it uses only the last filtered catalog this runtime handed out
// for the selection's route (RuntimeConfig.LastCatalog) and never reads a
// fresh one, so a boundary turn never waits on a catalog read. When no
// catalog is held, the selection is not rewritten.
//
// The rewrite follows the /model path: the newest model binds Name and
// ContextWindow from the held catalog and the selection is bound through
// BindSelection, so the canonical runtime_selection carries the same shape
// a /model switch would. Effort carries over unless the newest model does
// not allow it, in which case its DefaultEffort is used; Fast carries over
// unless the newest model does not allow it, in which case it becomes false.
// When the model-versions setting is "all" nothing is rewritten. A bind or
// validation failure leaves the selection unchanged (ok == false) instead
// of failing the turn.
func (c RuntimeConfig) RewriteSelectionToLatest(choice sessionstore.RuntimeSelection) (sessionstore.RuntimeSelection, *llm.ModelVersionRewrite, bool) {
	if c.ModelVersionsFilter().State().Models == "all" {
		return choice, nil, false
	}
	catalog, ok := c.LastCatalog(choice.Provider)
	if !ok || !catalog.Available {
		return choice, nil, false
	}
	toID, superseded := supersededTarget(catalog, choice.Model)
	if !superseded {
		return choice, nil, false
	}
	model, err := catalog.FindSelection(toID)
	if err != nil {
		return choice, nil, false
	}
	next := choice
	next.Provider = choice.Provider
	next.Model = model.ID
	next.Name = model.Name
	next.ContextWindow = model.ContextWindow
	next.Effort = choice.Effort
	if !model.AllowsEffort(next.Effort) {
		next.Effort = model.DefaultEffort
	}
	next.Fast = choice.Fast && model.AllowsFast(choice.Provider)
	bound, err := c.BindSelection(next)
	if err != nil {
		slog.Warn("model version rewrite selection not bound", "provider", choice.Provider, "from", choice.Model, "to", model.ID, "error", err)
		return choice, nil, false
	}
	rewrite := &llm.ModelVersionRewrite{
		Source:     "session",
		Provider:   choice.Provider,
		FromModel:  choice.Model,
		ToModel:    model.ID,
		FromEffort: string(choice.Effort),
		ToEffort:   string(bound.Effort),
		FromFast:   boolPtrOrNil(choice.Fast),
		ToFast:     boolPtrOrNil(bound.Fast),
		UsedModel:  model.ID,
	}
	return bound, rewrite, true
}

// WarmSelectionCatalog reads the Session route's catalog once so a resumed
// Session holds one for the next boundary rewrite (Job 4, DESIGN section
// 4-b). It is the host.Runtime.WarmSelectionCatalog hook: the Host calls it
// in the background when a resumed Session opens, and it must never block
// session creation. provider is the Session's selected route (the Host's
// configured route when empty). The read goes through RuntimeConfig.Catalog, which
// filters and remembers the result as the held LastCatalog; a failure is
// logged only. When a catalog is already held for the route, or the setting
// is "all" (no rewrite ever happens), it does nothing, so opening a Session
// whose catalog is already warm costs no read.
func (c RuntimeConfig) WarmSelectionCatalog(ctx context.Context, provider string) {
	if c.ModelVersionsFilter().State().Models == "all" {
		return
	}
	if provider == "" {
		provider = c.Identity.Provider.Provider
	}
	if _, held := c.LastCatalog(provider); held {
		return
	}
	if _, err := c.Catalog(ctx, provider); err != nil {
		slog.Warn("model version catalog warm read failed", "provider", provider, "error", err)
	}
}

// supersededTarget reports the newest model ID a superseded model rewrites
// to in catalog, following FindSelection matching: ID first, then a model
// whose ResolvedModel equals id. It mirrors the child-start helper in
// cmd/unreal-agent (supersededTarget) using the held catalog's Superseded
// map, which ApplyModelVersions recorded when the catalog was handed out.
func supersededTarget(catalog modelcatalog.Catalog, id string) (target string, ok bool) {
	if !catalog.Available || len(catalog.Superseded) == 0 || id == "" {
		return "", false
	}
	if t, hit := catalog.Superseded[id]; hit {
		return t, true
	}
	for _, m := range catalog.Models {
		if m.ResolvedModel != "" && m.ResolvedModel == id {
			if t, hit := catalog.Superseded[m.ID]; hit {
				return t, true
			}
			return "", false
		}
	}
	return "", false
}
