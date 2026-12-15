//go:build linux || darwin

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/profile"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

// versionRewriteFixture is a synthetic host whose catalog carries two
// versions of one tier (gpt-6.2-astra superseded by gpt-6.3-astra), so a
// child start's version handling can be exercised with no real model call.
// The 6.3 row does not offer the "max" effort and fast mode the 6.2 row does,
// so a rewrite must fall back to the newest row's default effort and to
// fast off, while an effort the newest row still offers is kept.
type versionRewriteFixture struct {
	c           agentrunner.RuntimeConfig
	parent      *host.Session
	modelFile   string
	versionsDir string
	savedBytes  []byte
}

const (
	oldAstra    = "gpt-6.2-astra"
	newAstra    = "gpt-6.3-astra"
	astraProv   = "openai-codex"
	parentProv  = "ollama"
	parentModel = "parent-model"
)

func astraVersionCatalog() modelcatalog.Catalog {
	fast := true
	return modelcatalog.Catalog{Available: true, Authoritative: true, Models: []modelcatalog.Model{
		{ID: newAstra, Efforts: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh}, DefaultEffort: llm.ReasoningEffortHigh},
		{ID: oldAstra, Efforts: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh, llm.ReasoningEffortMax}, DefaultEffort: llm.ReasoningEffortHigh, FastMode: &fast},
	}}
}

func newVersionRewriteFixture(t *testing.T, roleChoice subagentModelChoice) *versionRewriteFixture {
	t.Helper()
	dir := t.TempDir()
	backend := provider.Selection{Version: 1, Provider: astraProv, Model: provider.Model{ID: newAstra, Family: "openai-reasoning", Capabilities: []string{"tools", "reasoning"}}, Endpoint: "https://codex.invalid", Auth: codexReference(), Source: "test", MaxAttempts: 1}
	parentBackend := provider.Selection{Version: 1, Provider: parentProv, Model: provider.Model{ID: parentModel}, Endpoint: "http://127.0.0.1:11434", Auth: credential.Reference{Method: credential.None}, Source: "test", MaxAttempts: 1}
	parentIdentity := agentrunner.RuntimeIdentity{Version: 1, Workspace: dir, SystemPrompt: "parent prompt.", ReasoningEffort: llm.ReasoningEffortLow, Profile: profile.Default(), Provider: parentBackend}
	registry, err := registeredProviders(parentIdentity, map[string]agentrunner.ProviderRuntime{
		astraProv: {Provider: backend},
	})
	if err != nil {
		t.Fatal(err)
	}
	filter := agentrunner.NewModelVersionFilter(filepath.Join(dir, "model-versions.json"))
	c := agentrunner.RuntimeConfig{
		Identity:         parentIdentity,
		Providers:        registry,
		Backends:         map[string]agentrunner.ProviderRuntime{astraProv: {Provider: backend}},
		SessionDirectory: dir,
		ModelVersions:    filter,
		BuiltinSubagents: false,
		Credentials: credential.ResolverFunc(func(context.Context, credential.Reference) (credential.Material, error) {
			return credential.Material{}, nil
		}),
		Catalogs: map[string]func(context.Context) (modelcatalog.Catalog, error){
			astraProv: func(context.Context) (modelcatalog.Catalog, error) { return astraVersionCatalog(), nil },
			parentProv: func(context.Context) (modelcatalog.Catalog, error) {
				return modelcatalog.Catalog{Available: true, Authoritative: true, Models: []modelcatalog.Model{{ID: parentModel, Efforts: []llm.ReasoningEffort{llm.ReasoningEffortLow}, DefaultEffort: llm.ReasoningEffortLow}}}, nil
			},
		},
	}
	build, raw, err := agentrunner.NewRuntimeFactory(c)
	if err != nil {
		t.Fatal(err)
	}
	h, err := host.New(t.Context(), host.Config{Directory: dir, Build: build})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	parent, err := h.Create(t.Context(), host.Options{ID: "parent", Configuration: raw, Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatal(err)
	}
	saved := subagentModel{Version: 1, Provider: astraProv}
	saved.setRole("worker", roleChoice)
	modelFile := filepath.Join(dir, "subagent-model.json")
	if err := writeSubagentModel(modelFile, saved); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(modelFile)
	if err != nil {
		t.Fatal(err)
	}
	return &versionRewriteFixture{c: c, parent: parent, modelFile: modelFile, versionsDir: dir, savedBytes: before}
}

func (f *versionRewriteFixture) writeVersions(t *testing.T, mode string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.versionsDir, "model-versions.json"), []byte(`{"Version":1,"Models":"`+mode+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
}

func (f *versionRewriteFixture) childRuntime(t *testing.T, identity agentrunner.RuntimeIdentity) []byte {
	t.Helper()
	_, runtime, err := agentrunner.NewRuntimeFactory(agentrunner.RuntimeConfig{Identity: identity, Providers: f.c.Providers, SessionDirectory: f.c.SessionDirectory, Credentials: f.c.Credentials})
	if err != nil {
		t.Fatal(err)
	}
	return runtime
}

func (f *versionRewriteFixture) template(t *testing.T, name string) subagent.Template {
	t.Helper()
	identity := f.c.Identity
	identity.Provider = provider.Selection{Version: 1, Provider: astraProv, Model: provider.Model{ID: newAstra, Family: "openai-reasoning", Capabilities: []string{"tools", "reasoning"}}, Endpoint: "https://codex.invalid", Auth: codexReference(), Source: "test", MaxAttempts: 1}
	return subagent.Template{Workspace: identity.Workspace, Runtime: f.childRuntime(t, identity), Policy: permission.Config{Tools: []string{"Finish"}},
		Default: &subagent.RuntimeRequest{Provider: astraProv, Model: newAstra, Effort: llm.ReasoningEffortHigh}}
}

// leadTemplate is a lead start carrying its own worker template. The worker's
// recorded runtime names the newest model (as a built lead template does);
// the superseded model comes from the role setting the resolver applies.
func (f *versionRewriteFixture) leadTemplate(t *testing.T) subagent.Template {
	t.Helper()
	tmpl := f.template(t, "lead")
	worker := f.template(t, "worker-low")
	worker.Default = nil
	tmpl.Subagents = map[string]subagent.Template{"worker-low": worker}
	return tmpl
}

func (f *versionRewriteFixture) scope() subagentModelScope {
	return subagentModelScope{defaultFile: f.modelFile, sessionDirectory: f.c.SessionDirectory}
}

// resolve runs one start resolution with a fresh note sink, returning the
// chosen template, the notes, and any error.
func (f *versionRewriteFixture) resolve(t *testing.T, name string, template subagent.Template, requested *subagent.RuntimeRequest) (subagent.Template, []subagent.ModelVersionNote, error) {
	t.Helper()
	sink := subagent.NewVersionNoteSink()
	ctx := subagent.WithVersionNoteSink(t.Context(), sink)
	ctx = subagent.WithResolverContext(ctx, subagent.ResolverContext{Handle: "child-start-test"})
	chosen, err := childRuntimeResolverForLayer(f.c, f.scope(), "main")(ctx, f.parent, name, template, requested)
	return chosen, sink.Notes(), err
}

// activityRecords returns the ActivityRecords of the given kind in the parent
// Session's canonical history.
func (f *versionRewriteFixture) activityRecords(t *testing.T, kind string) []llm.ActivityRecord {
	t.Helper()
	v, err := f.parent.Inspect(0, 256)
	if err != nil {
		t.Fatal(err)
	}
	var out []llm.ActivityRecord
	for _, item := range v.History.Items {
		rec, ok := item.Data.(sessionstore.HostRecord)
		if !ok || rec.Activity == nil || rec.Activity.Kind != kind {
			continue
		}
		out = append(out, *rec.Activity)
	}
	return out
}

func selectionOf(t *testing.T, tmpl subagent.Template) *sessionstore.RuntimeSelection {
	t.Helper()
	s := sessionstore.SelectionFromConfiguration(tmpl.Runtime)
	if s == nil {
		t.Fatalf("no selection in runtime %s", string(tmpl.Runtime))
	}
	return s
}

// latest: a role setting naming the superseded version starts the child on
// the newest version. An effort the newest row still offers is kept; an
// effort it does not offer falls back to its default; fast it does not
// support becomes off. The settings file bytes never change.
func TestChildStartRewritesSupersededRoleModelLatest(t *testing.T) {
	for _, tc := range []struct {
		name       string
		effort     llm.ReasoningEffort
		wantEffort llm.ReasoningEffort
		wantFast   bool
	}{
		{name: "offered effort kept", effort: llm.ReasoningEffortLow, wantEffort: llm.ReasoningEffortLow, wantFast: false},
		{name: "unoffered effort and fast fall back", effort: llm.ReasoningEffortMax, wantEffort: llm.ReasoningEffortHigh, wantFast: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVersionRewriteFixture(t, subagentModelChoice{Provider: astraProv, Model: oldAstra, Effort: tc.effort, Fast: true})
			// latest is the default (no file).
			chosen, notes, err := f.resolve(t, "worker-low", f.template(t, "worker-low"), nil)
			if err != nil {
				t.Fatal(err)
			}
			sel := selectionOf(t, chosen)
			if sel.Model != newAstra || sel.Effort != tc.wantEffort || sel.Fast != tc.wantFast {
				t.Fatalf("selection = %+v, want model %s effort %s fast %v", sel, newAstra, tc.wantEffort, tc.wantFast)
			}
			if len(notes) != 1 || notes[0].Kind != llm.ActivityModelVersionRewrite || notes[0].Source != "role worker" ||
				notes[0].FromModel != oldAstra || notes[0].ToModel != newAstra || notes[0].Provider != astraProv ||
				notes[0].FromEffort != string(tc.effort) || notes[0].ToEffort != string(tc.wantEffort) {
				t.Fatalf("notes = %+v", notes)
			}
			if notes[0].FromFast == nil || !*notes[0].FromFast || notes[0].ToFast == nil || *notes[0].ToFast != tc.wantFast {
				t.Fatalf("fast before/after = %v/%v", notes[0].FromFast, notes[0].ToFast)
			}
			wantLine := "モデルの版を読み替えました: role worker の " + astraProv + "/" + oldAstra + " → " + newAstra
			if notes[0].Text != wantLine {
				t.Fatalf("note line = %q, want %q", notes[0].Text, wantLine)
			}
			records := f.activityRecords(t, llm.ActivityModelVersionRewrite)
			if len(records) != 1 || records[0].VersionRewrite == nil || records[0].VersionRewrite.FromModel != oldAstra || records[0].VersionRewrite.ToModel != newAstra || records[0].Reason != wantLine {
				t.Fatalf("records = %+v", records)
			}
			after, err := os.ReadFile(f.modelFile)
			if err != nil || string(after) != string(f.savedBytes) {
				t.Fatalf("settings file changed: %q vs %q (%v)", after, f.savedBytes, err)
			}
		})
	}
}

// latest: a template default naming the superseded version rewrites too,
// with source "template <name>".
func TestChildStartRewritesSupersededTemplateDefaultLatest(t *testing.T) {
	f := newVersionRewriteFixture(t, subagentModelChoice{})
	tmpl := f.template(t, "worker-high")
	tmpl.Default = &subagent.RuntimeRequest{Provider: astraProv, Model: oldAstra, Effort: llm.ReasoningEffortHigh}
	chosen, notes, err := f.resolve(t, "worker-high", tmpl, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sel := selectionOf(t, chosen); sel.Model != newAstra {
		t.Fatalf("model = %s, want %s", sel.Model, newAstra)
	}
	if len(notes) != 1 || notes[0].Source != "template worker-high" || notes[0].FromModel != oldAstra || notes[0].ToModel != newAstra {
		t.Fatalf("notes = %+v", notes)
	}
}

// latest: the parent's own selection inherited by the child rewrites; the
// non-authoritative escape hatch must not let the old version through. The
// parent Session's active selection is the old version itself.
func TestChildStartRewritesSupersededInheritedSelectionLatest(t *testing.T) {
	f := newVersionRewriteFixture(t, subagentModelChoice{})
	// The fixture parent already runs newAstra; point its active selection at
	// the old version by selecting it through the host selection path is not
	// available here, so drive selectChildModel directly with an active
	// selection equal to the choice (the escape-hatch shape).
	choice := sessionstore.RuntimeSelection{Version: 1, Provider: astraProv, Model: oldAstra, Effort: llm.ReasoningEffortLow}
	active := choice
	_, model, out, err := selectChildModelOutcome(t.Context(), f.c, &choice, nil, &active)
	if err != nil {
		t.Fatal(err)
	}
	if choice.Model != newAstra || model.ID != newAstra || !out.Rewritten || out.FromModel != oldAstra || out.ToModel != newAstra {
		t.Fatalf("choice=%+v model=%+v outcome=%+v", choice, model, out)
	}
	if out.FromEffort != llm.ReasoningEffortLow {
		t.Fatalf("outcome from effort = %s", out.FromEffort)
	}
}

// latest: an explicit --model naming the superseded version is refused with
// invalid_model and a hint naming the newest version and the all escape —
// with --provider and with a model-only request alike.
func TestChildStartRefusesSupersededExplicitModelLatest(t *testing.T) {
	f := newVersionRewriteFixture(t, subagentModelChoice{})
	for _, tc := range []struct {
		name      string
		requested *subagent.RuntimeRequest
	}{
		{name: "with provider", requested: &subagent.RuntimeRequest{Provider: astraProv, Model: oldAstra, Effort: llm.ReasoningEffortHigh}},
		{name: "model only", requested: &subagent.RuntimeRequest{Model: oldAstra, Effort: llm.ReasoningEffortHigh}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := f.resolve(t, "worker-low", f.template(t, "worker-low"), tc.requested)
			var refusal *subagent.RuntimeError
			if err == nil || !errorsAsRuntime(err, &refusal) || refusal.Code != "invalid_model" {
				t.Fatalf("err = %v, want invalid_model", err)
			}
			if !strings.Contains(refusal.Hint, newAstra) || !strings.Contains(refusal.Hint, "/model versions all") {
				t.Fatalf("hint = %q, want newest ID and /model versions all", refusal.Hint)
			}
			// The recorded notes stay empty: a refusal records nothing.
			if got := f.activityRecords(t, llm.ActivityModelVersionRewrite); len(got) != 0 {
				t.Fatalf("rewrite records after refusal = %+v", got)
			}
		})
	}
}

func operationFromSpec(t *testing.T, spec operation.Spec) operation.Operation {
	t.Helper()
	return operation.Operation{ID: "child-handle", ToolName: "SubagentStart", Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength}
}

func errorsAsRuntime(err error, target **subagent.RuntimeError) bool {
	for err != nil {
		if re, ok := err.(*subagent.RuntimeError); ok {
			*target = re
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// latest: when the catalog is unavailable the saved version is used as
// written (today's behaviour): no rewrite, no record.
func TestChildStartKeepsSavedModelWhenCatalogUnavailableLatest(t *testing.T) {
	f := newVersionRewriteFixture(t, subagentModelChoice{Provider: astraProv, Model: oldAstra, Effort: llm.ReasoningEffortLow})
	f.c.Catalogs[astraProv] = func(context.Context) (modelcatalog.Catalog, error) {
		return modelcatalog.Catalog{Problem: "down"}, nil
	}
	// childProviderCatalog refuses an unavailable catalog with
	// provider_unavailable; that is today's behaviour and stays. The rewrite
	// additionally must not invent a target from an unavailable catalog:
	// selectChildModelOutcome reports no rewrite.
	choice := sessionstore.RuntimeSelection{Version: 1, Provider: astraProv, Model: oldAstra, Effort: llm.ReasoningEffortLow}
	_, _, out, err := selectChildModelOutcome(t.Context(), f.c, &choice, nil, &choice)
	if err == nil {
		t.Fatalf("unavailable catalog started a child: choice=%+v outcome=%+v", choice, out)
	}
	var refusal *subagent.RuntimeError
	if !errorsAsRuntime(err, &refusal) || refusal.Code != "provider_unavailable" {
		t.Fatalf("err = %v, want provider_unavailable (unchanged behaviour)", err)
	}
	if out.Rewritten || out.AllOld {
		t.Fatalf("outcome invented a rewrite from an unavailable catalog: %+v", out)
	}
	if choice.Model != oldAstra {
		t.Fatalf("model changed without a catalog: %s", choice.Model)
	}
}

// all: a role setting naming the superseded version starts on that version
// as written, with a model_version_old record and the CLI note line; the
// newest version gets no mark.
func TestChildStartKeepsSupersededModelAllMode(t *testing.T) {
	f := newVersionRewriteFixture(t, subagentModelChoice{Provider: astraProv, Model: oldAstra, Effort: llm.ReasoningEffortLow})
	f.writeVersions(t, "all")
	chosen, notes, err := f.resolve(t, "worker-low", f.template(t, "worker-low"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if sel := selectionOf(t, chosen); sel.Model != oldAstra {
		t.Fatalf("model = %s, want kept %s", sel.Model, oldAstra)
	}
	if len(notes) != 1 || notes[0].Kind != llm.ActivityModelVersionOld || notes[0].UsedID != oldAstra || notes[0].LatestModel != newAstra || notes[0].Source != "role worker" {
		t.Fatalf("notes = %+v", notes)
	}
	records := f.activityRecords(t, llm.ActivityModelVersionOld)
	if len(records) != 1 || records[0].VersionOld == nil || records[0].VersionOld.UsedModel != oldAstra || records[0].VersionOld.LatestModel != newAstra || records[0].VersionOld.Handle != "child-start-test" {
		t.Fatalf("records = %+v", records)
	}
	if got := f.activityRecords(t, llm.ActivityModelVersionRewrite); len(got) != 0 {
		t.Fatalf("rewrite records in all mode = %+v", got)
	}
	// The newest version gets no old record.
	f2 := newVersionRewriteFixture(t, subagentModelChoice{Provider: astraProv, Model: newAstra, Effort: llm.ReasoningEffortLow})
	f2.writeVersions(t, "all")
	chosen2, notes2, err := f2.resolve(t, "worker-low", f2.template(t, "worker-low"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if sel := selectionOf(t, chosen2); sel.Model != newAstra {
		t.Fatalf("newest model changed: %+v", sel)
	}
	if len(notes2) != 0 {
		t.Fatalf("notes for newest version = %+v", notes2)
	}
	// An explicit --model naming the old version (with and without
	// --provider) is also used as written and marked old.
	for _, requested := range []*subagent.RuntimeRequest{{Provider: astraProv, Model: oldAstra}, {Model: oldAstra}} {
		f3 := newVersionRewriteFixture(t, subagentModelChoice{Provider: astraProv, Model: newAstra, Effort: llm.ReasoningEffortLow})
		f3.writeVersions(t, "all")
		chosen3, notes3, err := f3.resolve(t, "worker-low", f3.template(t, "worker-low"), requested)
		if err != nil {
			t.Fatalf("requested %+v: %v", requested, err)
		}
		if sel := selectionOf(t, chosen3); sel.Model != oldAstra {
			t.Fatalf("requested %+v: model = %s, want %s", requested, sel.Model, oldAstra)
		}
		if len(notes3) != 1 || notes3[0].Kind != llm.ActivityModelVersionOld || notes3[0].UsedID != oldAstra || notes3[0].LatestModel != newAstra || notes3[0].Source != "--model" {
			t.Fatalf("requested %+v: notes = %+v", requested, notes3)
		}
		if records := f3.activityRecords(t, llm.ActivityModelVersionOld); len(records) != 1 || records[0].VersionOld == nil || records[0].VersionOld.Handle != "child-start-test" {
			t.Fatalf("requested %+v: records = %+v", requested, records)
		}
	}
}

// latest: when the catalog gains a newer version on the next read, the next
// start rewrites to it (the filter reads the file and the catalog each time;
// here the catalog itself grows).
func TestChildStartRewritesToNewerVersionOnLaterCatalog(t *testing.T) {
	f := newVersionRewriteFixture(t, subagentModelChoice{Provider: astraProv, Model: oldAstra, Effort: llm.ReasoningEffortLow})
	// First catalog: 6.3 is newest, so 6.2 rewrites to 6.3.
	chosen, _, err := f.resolve(t, "worker-low", f.template(t, "worker-low"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if sel := selectionOf(t, chosen); sel.Model != newAstra {
		t.Fatalf("first start model = %s, want %s", sel.Model, newAstra)
	}
	// The catalog gains 6.4; the next start (same saved file) rewrites there.
	f.c.Catalogs[astraProv] = func(context.Context) (modelcatalog.Catalog, error) {
		c := astraVersionCatalog()
		c.Models = append([]modelcatalog.Model{{ID: "gpt-6.4-astra", Efforts: []llm.ReasoningEffort{llm.ReasoningEffortHigh}, DefaultEffort: llm.ReasoningEffortHigh}}, c.Models...)
		return c, nil
	}
	chosen, notes, err := f.resolve(t, "worker-low", f.template(t, "worker-low"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if sel := selectionOf(t, chosen); sel.Model != "gpt-6.4-astra" {
		t.Fatalf("second start model = %s, want gpt-6.4-astra", sel.Model)
	}
	if len(notes) != 1 || notes[0].ToModel != "gpt-6.4-astra" {
		t.Fatalf("notes = %+v", notes)
	}
}

// latest: a worker bound below a lead whose role setting names the
// superseded version rewrites in the lead's template instead of failing it.
func TestChildStartRewritesSupersededLeadWorkerRoleModelLatest(t *testing.T) {
	f := newVersionRewriteFixture(t, subagentModelChoice{Provider: astraProv, Model: oldAstra, Effort: llm.ReasoningEffortMax})
	tmpl := f.leadTemplate(t)
	chosen, notes, err := f.resolve(t, "lead", tmpl, nil)
	if err != nil {
		t.Fatal(err)
	}
	worker := chosen.Subagents["worker-low"]
	sel := selectionOf(t, worker)
	if sel.Model != newAstra || sel.Effort != llm.ReasoningEffortHigh {
		t.Fatalf("lead worker selection = %+v, want %s/high", sel, newAstra)
	}
	found := false
	for _, n := range notes {
		if n.Kind == llm.ActivityModelVersionRewrite && n.Source == "role worker (lead)" && n.FromModel == oldAstra && n.ToModel == newAstra {
			found = true
		}
	}
	if !found {
		t.Fatalf("notes = %+v", notes)
	}
	if got := f.activityRecords(t, llm.ActivityModelVersionRewrite); len(got) == 0 {
		t.Fatalf("no rewrite record on the parent Session")
	}
	after, err := os.ReadFile(f.modelFile)
	if err != nil || string(after) != string(f.savedBytes) {
		t.Fatalf("settings file changed: %q vs %q (%v)", after, f.savedBytes, err)
	}
}

// The CLI start output carries the recorded line from the canonical Plan.
func TestSubagentStartOutputCarriesVersionNoteLine(t *testing.T) {
	plan := subagent.Plan{Version: 1, Action: "start", ParentID: "parent", Template: "worker-low", Text: "task",
		Configuration: &subagent.Template{Workspace: t.TempDir(), Runtime: []byte(`{}`)},
		VersionNotes:  []subagent.ModelVersionNote{{Kind: llm.ActivityModelVersionRewrite, Text: "モデルの版を読み替えました: role worker の openai-codex/gpt-6.2-astra → gpt-6.3-astra"}}}
	lines := plan.VersionNoteLines()
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "モデルの版を読み替えました:") {
		t.Fatalf("lines = %v", lines)
	}
	// decodeChildState carries the notes onto childState, whose start output
	// prints them (see subagentCLI.start).
	spec, err := subagent.NewSpec(plan)
	if err != nil {
		t.Fatal(err)
	}
	op := operationFromSpec(t, spec)
	state, ok := decodeChildState("parent", op)
	if !ok {
		t.Fatal("decodeChildState refused the plan")
	}
	got := state.versionNoteLines()
	if len(got) != 1 || got[0] != lines[0] {
		t.Fatalf("childState lines = %v", got)
	}
}
