//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

func TestPurposeFallbackOrderedAndFrozen(t *testing.T) {
	for _, layer := range []string{"main", "lead"} {
		t.Run(layer, func(t *testing.T) {
			f := newVersionRewriteFixture(t, subagentModelChoice{Provider: astraProv, Model: newAstra})
			scope := f.scope()
			cfg, err := scope.purposes(t.Context(), f.parent.ID)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Purposes[3].Candidates = []subagentModelChoice{
				{Provider: astraProv, Model: "removed", Effort: "max", Fast: true},
				{Provider: astraProv, Model: oldAstra, Effort: "high"}, // usable via version rewrite, but manual
				{Provider: "missing-route", Model: "missing", AllowFallback: true},
				{Provider: parentProv, Model: parentModel, AllowFallback: true},
				{Provider: astraProv, Model: newAstra, Effort: "low", AllowFallback: true},
			}
			cfg.Purposes[3].MaxActive, cfg.Purposes[3].MaxPerParent = 4, 2
			if layer == "lead" {
				cfg.Purposes[3].Parents = []string{"implementation-lead"}
			}
			cfg, err = scope.savePurposes(f.parent.ID, cfg)
			if err != nil {
				t.Fatal(err)
			}
			base := f.template(t, "worker-low")
			resolve := childRuntimeResolverForLayer(f.c, scope, layer)
			source := scope.childPurposes
			if layer == "lead" {
				cfgRuntime := f.c
				configureWorkerModels(&cfgRuntime, f.modelFile, nil, subagent.ChildConfig{ParentID: f.parent.ID, PurposeID: "implementation-lead", Layer: layer})
				resolve = cfgRuntime.ResolveChildRuntime
				source = cfgRuntime.ChildPurposes
				base.Default = nil
			}
			opts := subagent.StartOptions{PurposeID: "review", Purposes: source}
			name, tmpl, err := opts.ResolveStart(t.Context(), f.parent.ID, map[string]subagent.Template{"worker-low": base}, "*")
			if err != nil {
				t.Fatal(err)
			}
			sink := subagent.NewVersionNoteSink()
			chosen, err := resolve(subagent.WithVersionNoteSink(t.Context(), sink), f.parent, name, tmpl, nil)
			if err != nil {
				t.Fatal(err)
			}
			sel := selectionOf(t, chosen)
			if sel.Provider != parentProv || sel.Model != parentModel || sel.Effort != "low" || sel.Fast ||
				chosen.PurposeChoice.Model != "removed" || chosen.PurposeRevision != cfg.Revision ||
				chosen.PurposeMaxActive != 4 || chosen.PurposeMaxPerParent != 2 || len(chosen.PurposeFallbacks) != 0 {
				t.Fatalf("wrong selection %+v %+v", sel, chosen.PurposeChoice)
			}
			notes := sink.Notes()
			if len(notes) != 1 || notes[0].Kind != llm.ActivityChildModelUnavailable || !strings.Contains(notes[0].Text, parentProv+"/"+parentModel) || !strings.Contains(notes[0].Text, "removed") {
				t.Fatalf("missing switch notice: %+v", notes)
			}
			if err = childTemplateValidator(f.c)(base, chosen); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPurposeFallbackPreflightOnly(t *testing.T) {
	for _, tc := range []struct {
		name          string
		err           error
		switchAllowed bool
	}{
		{"first-works", nil, false},
		{"login", &credential.Error{Code: "external_reauth_required"}, true},
		{"store-busy", &credential.Error{Code: "lock_failed"}, false},
		{"store-permissions", &credential.Error{Code: "insecure_storage"}, false},
		{"limit", &claudeagent.Error{Code: "usage_limit_reached"}, true},
		{"cancel", context.Canceled, false},
		{"timeout", context.DeadlineExceeded, false},
		{"permission", &permission.Error{Code: permission.Denied}, false},
		{"unknown", errors.New("private provider detail"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVersionRewriteFixture(t, subagentModelChoice{Provider: astraProv, Model: newAstra})
			base := f.template(t, "worker-low")
			base.PurposeID = "review"
			base.PurposeChoice = &subagent.PurposeCandidate{Provider: astraProv, Model: newAstra}
			base.PurposeFallbacks = []subagent.PurposeCandidate{{Provider: parentProv, Model: parentModel}}
			calls := 0
			f.c.Health = map[string]func(context.Context) error{
				astraProv:  func(context.Context) error { return tc.err },
				parentProv: func(context.Context) error { calls++; return nil },
			}
			chosen, notes, err := f.resolve(t, "worker-low", base, nil)
			if tc.switchAllowed {
				if err != nil || calls != 1 || len(notes) != 1 || selectionOf(t, chosen).Provider != parentProv {
					t.Fatalf("switch: calls %d, notes %+v, err %v", calls, notes, err)
				}
			} else if calls != 0 || len(notes) != 0 || (tc.err != nil) != (err != nil) || err != nil && strings.Contains(err.Error(), "private provider detail") {
				t.Fatalf("unexpected switch or detail: calls %d, notes %+v, err %v", calls, notes, err)
			}
		})
	}
}

func TestPurposeFallbackExclusionsAndRewrite(t *testing.T) {
	f := newVersionRewriteFixture(t, subagentModelChoice{Provider: astraProv, Model: newAstra})
	b := f.template(t, "worker-low")
	b.PurposeID = "review"
	b.PurposeChoice = &subagent.PurposeCandidate{Provider: astraProv, Model: "missing"}
	b.PurposeFallbacks = []subagent.PurposeCandidate{{Provider: parentProv, Model: parentModel}}
	calls := 0
	f.c.Health = map[string]func(context.Context) error{parentProv: func(context.Context) error { calls++; return nil }}
	refuse := func(base subagent.Template, req *subagent.RuntimeRequest, want string) {
		t.Helper()
		_, notes, err := f.resolve(t, "worker-low", base, req)
		if err == nil || !strings.Contains(err.Error(), want) || len(notes) != 0 || calls != 0 {
			t.Fatalf("wanted %s, err %v notes %+v calls %d", want, err, notes, calls)
		}
	}
	refuse(b, &subagent.RuntimeRequest{Effort: "high"}, "invalid_model")
	refuse(b, &subagent.RuntimeRequest{Provider: astraProv, Model: "explicit"}, "invalid_model")
	plain := b
	plain.PurposeID = ""
	refuse(plain, nil, "invalid_model")
	noConsent := b
	noConsent.PurposeFallbacks = nil
	refuse(noConsent, nil, "invalid_model")
	invalid := b
	invalid.PurposeFallbacks = []subagent.PurposeCandidate{{Provider: astraProv, Model: "also-missing"}}
	refuse(invalid, nil, "許可済みの切替候補も利用できません")
	// Authorizing an older model does not authorize its successor as fallback.
	superseded := b
	superseded.PurposeFallbacks = []subagent.PurposeCandidate{{Provider: astraProv, Model: oldAstra}}
	refuse(superseded, nil, "許可済みの切替候補も利用できません")
	// A later error while binding a lead's own worker can report
	// invalid_model too. It must never switch the lead.
	lead := f.leadTemplate(t)
	lead.PurposeID = "implementation-lead"
	lead.PurposeChoice = &subagent.PurposeCandidate{Provider: astraProv, Model: newAstra}
	lead.PurposeFallbacks = b.PurposeFallbacks
	cfg := f.scope()
	m, err := cfg.read(t.Context(), f.parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	m.setRole("worker", subagentModelChoice{Provider: astraProv, Model: "gone"})
	if err = writeSubagentModel(cfg.file(f.parent.ID), m); err != nil {
		t.Fatal(err)
	}
	if _, notes, err := f.resolve(t, "lead", lead, nil); err == nil || !strings.Contains(err.Error(), "invalid_model") || calls != 0 || len(notes) != 0 {
		t.Fatalf("worker failure switched the lead %v %+v calls %d", err, notes, calls)
	}
	b.PurposeChoice = &subagent.PurposeCandidate{Provider: astraProv, Model: oldAstra}
	chosen, notes, err := f.resolve(t, "worker-low", b, nil)
	if err != nil || calls != 0 || selectionOf(t, chosen).Model != newAstra || len(notes) != 1 || notes[0].Kind != llm.ActivityModelVersionRewrite {
		t.Fatalf("upgrade failed %v %+v", err, notes)
	}
	b.PurposeChoice = &subagent.PurposeCandidate{Provider: astraProv, Model: newAstra}
	broken := b
	broken.Runtime = nil
	refuse(broken, nil, "invalid_template")
	clear := b
	clear.PurposeChoice = &subagent.PurposeCandidate{Provider: astraProv, Model: newAstra, Effort: "max"}
	chosen, notes, err = f.resolve(t, "worker-low", clear, nil)
	if err != nil || calls != 1 || selectionOf(t, chosen).Provider != parentProv || len(notes) != 1 {
		t.Fatalf("unsupported effort fallback %v %+v", err, notes)
	}
	ctx, cancel := context.WithCancel(t.Context())
	f.c.Catalogs[astraProv] = func(context.Context) (modelcatalog.Catalog, error) { cancel(); return astraVersionCatalog(), nil }
	_, err = childRuntimeResolverForLayer(f.c, f.scope(), "main")(ctx, f.parent, "worker-low", clear, nil)
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("cancellation %v calls=%d", err, calls)
	}
}
