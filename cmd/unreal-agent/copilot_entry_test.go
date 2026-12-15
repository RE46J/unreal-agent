//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/copilotagent"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/internal/testcopilot"
)

// copilotRefusedModels are the IDs no setting accepts: the synthetic auto
// model, its Fusion alias in either case, and the tier id the CLI's models.list
// carries (U21).
var copilotRefusedModels = []string{"auto", "AUTO", "fusion", "Fusion", "fake-tier"}

// copilotOfferedCatalog is what selectableModels leaves of the fake CLI's
// models.list: the concrete chat model only.
var copilotOfferedCatalog = modelcatalog.Catalog{Available: true, Authoritative: true, Source: "synthetic Copilot CLI",
	Models: []modelcatalog.Model{{ID: "fake-copilot-1", Name: "Fake Copilot 1", Efforts: []llm.ReasoningEffort{"low", "high"}, DefaultEffort: "high", ContextWindow: 200000}}}

// copilotSettingRuntime is a Session's runtime over the Copilot CLI route, with
// the catalog the CLI lists.
func copilotSettingRuntime(t *testing.T, cfg serveConfiguration, live *agentrunner.DiscoveredBackends) agentrunner.RuntimeConfig {
	t.Helper()
	registry, err := registeredProviders(cfg.Runtime, nil)
	if err != nil {
		t.Fatal(err)
	}
	return agentrunner.RuntimeConfig{Identity: cfg.Runtime, Providers: registry, Discovered: live, SessionDirectory: t.TempDir(),
		Credentials: credential.ResolverFunc(func(context.Context, credential.Reference) (credential.Material, error) {
			return credential.Material{}, nil
		}),
		Catalogs: map[string]func(context.Context) (modelcatalog.Catalog, error){
			copilotagent.ProviderID: func(context.Context) (modelcatalog.Catalog, error) { return copilotOfferedCatalog, nil },
		},
	}
}

// copilotSettingOwner opens a Session on the route, as the Host does.
func copilotSettingOwner(t *testing.T, c agentrunner.RuntimeConfig, id string) *host.Session {
	t.Helper()
	build, raw, err := agentrunner.NewRuntimeFactory(c)
	if err != nil {
		t.Fatal(err)
	}
	h, err := host.New(t.Context(), host.Config{Directory: c.SessionDirectory, Build: build})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	owner, err := h.Create(t.Context(), host.Options{ID: session.ID(id), Configuration: raw, Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatal(err)
	}
	return owner
}

// A model-only request is answered from every catalog, so the same refusals
// hold when the provider is named and when only the model is.
func copilotModelRequestTemplate(t *testing.T, c agentrunner.RuntimeConfig) subagent.Template {
	t.Helper()
	_, raw, err := agentrunner.NewRuntimeFactory(c)
	if err != nil {
		t.Fatal(err)
	}
	return subagent.Template{Workspace: c.Identity.Workspace, Runtime: raw,
		Policy:  permission.Config{Tools: tool.StaticNames(), FilesystemUnrestricted: true, NetworkUnrestricted: true, ProcessMode: permission.ProcessUnrestricted},
		Default: &subagent.RuntimeRequest{Provider: copilotagent.ProviderID, Model: "fake-copilot-1", Effort: "high"}}
}

// `subagent start --provider github-copilot --model X` refuses auto, Fusion and
// a tier name in every spelling and keeps the child on the connection the start
// named; a concrete model still starts (U21).
func TestCopilotChildStartRefusesAutoFusionAndTier(t *testing.T) {
	f := testcopilot.New(t)
	cfg := copilotRouteConfiguration(t, f)
	runtime := copilotSettingRuntime(t, cfg, nil)
	owner := copilotSettingOwner(t, runtime, "copilot-start")
	template := copilotModelRequestTemplate(t, runtime)
	resolve := childRuntimeResolverForLayer(runtime, subagentModelScope{}, "main")
	for _, id := range copilotRefusedModels {
		for _, request := range []*subagent.RuntimeRequest{
			{Provider: copilotagent.ProviderID, Model: id},
			{Model: id},
		} {
			chosen, err := resolve(t.Context(), owner, "lead", template, request)
			var failure *subagent.RuntimeError
			if !errors.As(err, &failure) || failure.Code != "invalid_model" {
				t.Fatalf("a child start accepted %+v: %v (%+v)", request, err, sessionstore.SelectionFromConfiguration(chosen.Runtime))
			}
			// The refusal names no other connection: the child was never bound.
			if selected := sessionstore.SelectionFromConfiguration(chosen.Runtime); selected != nil &&
				selected.Provider == copilotagent.ProviderID && selected.Model == id {
				t.Fatalf("the refused start bound %+v", selected)
			}
		}
	}
	chosen, err := resolve(t.Context(), owner, "lead", template, &subagent.RuntimeRequest{Provider: copilotagent.ProviderID, Model: "fake-copilot-1", Effort: "low"})
	if err != nil {
		t.Fatalf("a concrete model did not start: %v", err)
	}
	selected := sessionstore.SelectionFromConfiguration(chosen.Runtime)
	if selected == nil || selected.Provider != copilotagent.ProviderID || selected.Model != "fake-copilot-1" || selected.Effort != "low" {
		t.Fatalf("the child's selection = %+v", selected)
	}
}

// A saved role file that already names auto, Fusion or a tier (written by hand
// or by an older build) does not reach the next child start: the start reports
// invalid_model instead of running another model or connection (U21).
func TestCopilotSavedRoleRefusesAutoFusionAndTier(t *testing.T) {
	f := testcopilot.New(t)
	cfg := copilotRouteConfiguration(t, f)
	runtime := copilotSettingRuntime(t, cfg, nil)
	owner := copilotSettingOwner(t, runtime, "copilot-saved")
	template := copilotModelRequestTemplate(t, runtime)
	path := filepath.Join(t.TempDir(), "subagent-model.json")
	scope := subagentModelScope{defaultFile: path, sessionDirectory: runtime.SessionDirectory}
	resolve := childRuntimeResolverForLayer(runtime, scope, "main")
	save := func(model string) {
		t.Helper()
		saved := subagentModel{Version: 2, Roles: &subagentRoleModels{}}
		saved.setRole("lead", subagentModelChoice{Provider: copilotagent.ProviderID, Model: model})
		if err := writeSubagentModel(path, saved); err != nil {
			t.Fatal(err)
		}
		// The Session's own snapshot is what its start reads.
		if err := os.MkdirAll(scope.directory(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeSubagentModel(scope.file(owner.ID), saved); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range copilotRefusedModels {
		save(id)
		chosen, err := resolve(t.Context(), owner, "lead", template, nil)
		var failure *subagent.RuntimeError
		if !errors.As(err, &failure) || failure.Code != "invalid_model" {
			t.Fatalf("a saved %q started a child: %v (%+v)", id, err, sessionstore.SelectionFromConfiguration(chosen.Runtime))
		}
	}
	// A saved concrete model still starts the child on that connection.
	saved := subagentModel{Version: 2, Roles: &subagentRoleModels{}}
	saved.setRole("lead", subagentModelChoice{Provider: copilotagent.ProviderID, Model: "fake-copilot-1", Effort: "low"})
	for _, file := range []string{path, scope.file(owner.ID)} {
		if err := writeSubagentModel(file, saved); err != nil {
			t.Fatal(err)
		}
	}
	chosen, err := resolve(t.Context(), owner, "lead", template, nil)
	if err != nil {
		t.Fatalf("a saved concrete model did not start: %v", err)
	}
	selected := sessionstore.SelectionFromConfiguration(chosen.Runtime)
	if selected == nil || selected.Provider != copilotagent.ProviderID || selected.Model != "fake-copilot-1" {
		t.Fatalf("the child's selection = %+v", selected)
	}
}

// /model's selection and `subagent model set` (the Host's `subagent.select`)
// refuse the same IDs through the running Host, and a concrete model goes
// through. The role file keeps its previous choice when the set is refused
// (U21).
func TestCopilotHostSettingsRefuseAutoFusionAndTier(t *testing.T) {
	f := testcopilot.New(t)
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	cfg := copilotRouteConfiguration(t, f)
	directory := privateCLIDirectory(t)
	modelFile := filepath.Join(directory, "subagent-model.json")
	client, _ := startMultiChildCLIWith(t, testCLI(t, true), cfg, directory, 2*time.Minute, "--subagent-model-file", modelFile)
	view, err := client.Open(t.Context(), host.Create, "copilot-settings")
	if err != nil {
		t.Fatal(err)
	}
	// The route must offer the CLI's concrete model, or the refusals prove nothing.
	catalog, err := modelExchange(t.Context(), client.Extension, modelRequest{Action: "model.catalog", ID: "copilot-settings", Provider: copilotagent.ProviderID})
	if err != nil || catalog.Catalog == nil || !catalog.Catalog.Available {
		t.Fatal("the Copilot catalog is unreadable:", err)
	}
	if !slices.ContainsFunc(catalog.Catalog.Models, func(m modelcatalog.Model) bool { return m.ID == "fake-copilot-1" }) {
		t.Fatalf("the catalog does not offer the CLI's model: %+v", catalog.Catalog.Models)
	}
	for _, id := range copilotRefusedModels {
		_, err := modelExchange(t.Context(), client.Extension, modelRequest{Action: "model.select", ID: "copilot-settings", Generation: view.Generation,
			Selection: sessionstore.RuntimeSelection{Version: 1, Provider: copilotagent.ProviderID, Model: id, Effort: "high", RequestID: "select-" + id}})
		if err == nil {
			t.Fatalf("/model accepted %q", id)
		}
		// The refusal names the closed code /model's request fails with, and
		// no other connection.
		if !strings.HasPrefix(err.Error(), "selection_unavailable") {
			t.Fatalf("/model's refusal of %q = %v", id, err)
		}
		if strings.Contains(err.Error(), "openai-codex") || strings.Contains(err.Error(), "claude") {
			t.Fatalf("/model offered another connection for %q: %v", id, err)
		}
	}
	// The recorded selection still names the configured concrete model.
	inspectInteractive(t, client, "copilot-settings", func(v host.View) bool {
		return multiReport(t, v).Selection != nil && multiReport(t, v).Selection.Model == "fake-copilot-1"
	})
	for _, id := range copilotRefusedModels {
		reply, err := modelExchange(t.Context(), client.Extension, modelRequest{Action: "subagent.select", ID: "copilot-settings", Role: "worker",
			Selection: sessionstore.RuntimeSelection{Version: 1, Provider: copilotagent.ProviderID, Model: id, Effort: "high"}})
		if err == nil {
			t.Fatalf("subagent model set accepted %q: %+v", id, reply)
		}
		// A role setting is a model choice, so its refusal is invalid_model.
		if !strings.HasPrefix(err.Error(), "invalid_model") {
			t.Fatalf("subagent model set's refusal of %q = %v", id, err)
		}
	}
	if saved, err := readSubagentModel(modelFile); err == nil && slices.ContainsFunc(subagentRoleGroups, func(role string) bool {
		choice := saved.choice(role)
		return choice.Provider == copilotagent.ProviderID && slices.Contains(copilotRefusedModels, choice.Model)
	}) {
		t.Fatalf("a refused role setting was saved: %+v", saved)
	}
	// A concrete model goes through /model's own selection with the revision
	// /model starts from, and is saved as a role setting.
	revision := multiReport(t, view).Selection.Revision
	if _, err := modelExchange(t.Context(), client.Extension, modelRequest{Action: "model.select", ID: "copilot-settings", Generation: view.Generation, Expected: revision,
		Selection: sessionstore.RuntimeSelection{Version: 1, Provider: copilotagent.ProviderID, Model: "fake-copilot-1", Effort: "low", RequestID: "select-concrete"}}); err != nil {
		t.Fatalf("/model refused the CLI's concrete model: %v", err)
	}
	inspectInteractive(t, client, "copilot-settings", func(v host.View) bool {
		return runtimeChoiceRecorded(v, sessionstore.HostRuntimeSelection, "fake-copilot-1")
	})
	if _, err := modelExchange(t.Context(), client.Extension, modelRequest{Action: "subagent.select", ID: "copilot-settings", Role: "worker",
		Selection: sessionstore.RuntimeSelection{Version: 1, Provider: copilotagent.ProviderID, Model: "fake-copilot-1", Effort: "high"}}); err != nil {
		t.Fatalf("a concrete model was refused: %v", err)
	}
	if !copilotRoleSaved(t, client, "copilot-settings") {
		t.Fatal("the concrete role choice was not kept")
	}
}

// copilotRoleSaved reports whether the Session's worker role now names the
// Copilot CLI's concrete model.
func copilotRoleSaved(t *testing.T, client *gateway.Client, id string) bool {
	t.Helper()
	view, err := client.Inspect(t.Context(), session.ID(id), 0, 256)
	if err != nil {
		return false
	}
	for _, item := range view.History.Items {
		record, ok := item.Data.(sessionstore.HostRecord)
		if !ok || record.Activity == nil || record.Activity.Kind != "subagent_model_set" {
			continue
		}
		if record.Activity.Provider == copilotagent.ProviderID && record.Activity.Model == "fake-copilot-1" {
			return true
		}
	}
	return false
}

// After the Host starts again, the Session that chose the Copilot route resumes
// on the recorded model and effort without waiting for a search, and the role
// setting it saved is used by the next child start (U21).
func TestCopilotSelectionAndRoleSurviveAHostRestart(t *testing.T) {
	f := testcopilot.New(t)
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	// The route is recorded in the runtime itself, so a restart uses it as
	// recorded and never looks for the CLI again.
	cfg := copilotRouteConfiguration(t, f)
	f.Set(t, testcopilot.Config{Final: "Copilot resumed"})
	client, sessions, _ := startInteractiveHost(t, cfg, "--normal-runtime")
	view, err := client.Open(t.Context(), host.Create, "copilot-restart")
	if err != nil {
		t.Fatal(err)
	}
	version, err := client.Version(t.Context(), "copilot-restart")
	if err != nil {
		t.Fatal(err)
	}
	// Opening the Session bound the catalog's window through one canonical
	// selection, so the plan's revision is what /model starts from.
	revision := multiReport(t, view).Selection.Revision
	if _, err := modelExchange(t.Context(), client.Extension, modelRequest{Action: "model.select", ID: "copilot-restart", Generation: version.Generation, Expected: revision,
		Selection: sessionstore.RuntimeSelection{Version: 1, Provider: copilotagent.ProviderID, Model: "fake-copilot-1", Effort: "low", RequestID: "restart-select"}}); err != nil {
		t.Fatal("the recorded Copilot route could not be selected", err)
	}
	inspectInteractive(t, client, "copilot-restart", func(v host.View) bool {
		return runtimeChoiceRecorded(v, sessionstore.HostRuntimeSelection, "fake-copilot-1")
	})
	// The role setting for the Session names the Copilot route; the restarted
	// Host reads it back and a child start uses it.
	modelFile := filepath.Join(sessions, "subagent-model.json")
	scope := subagentModelScope{defaultFile: modelFile, sessionDirectory: sessions}
	saved := subagentModel{Version: 2, Roles: &subagentRoleModels{}}
	saved.setRole("lead", subagentModelChoice{Provider: copilotagent.ProviderID, Model: "fake-copilot-1", Effort: "low"})
	for _, file := range []string{modelFile, scope.file("copilot-restart")} {
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeSubagentModel(file, saved); err != nil {
			t.Fatal(err)
		}
	}
	stopMultiSession(t, client, view)
	// A second Host on the same session directory resumes the Session.
	restarted, _, _ := startInteractiveHost(t, cfg, "--normal-runtime", "--session-directory", sessions, "--subagent-model-file", modelFile)
	resumed, err := restarted.Open(t.Context(), host.Resume, "copilot-restart")
	if err != nil {
		t.Fatal("the Copilot Session did not resume:", err)
	}
	// The restarted Host reads the saved role back through the Host, so the
	// next child start uses the Copilot route (U20, U21).
	shown, err := modelExchange(t.Context(), restarted.Extension, modelRequest{Action: "subagent.providers", ID: "copilot-restart"})
	if err != nil {
		t.Fatal(err)
	}
	if role := shown.SubagentRoles["lead"]; role.Provider != copilotagent.ProviderID || role.Model != "fake-copilot-1" || role.Effort != "low" {
		t.Fatalf("the saved role did not come back: %+v", shown.SubagentRoles)
	}
	before := len(f.Calls(t))
	submitInteractive(t, restarted, resumed, "restart-turn", "Continue.")
	end := inspectInteractive(t, restarted, "copilot-restart", func(v host.View) bool {
		return hasFinalText(v, "Copilot resumed") && v.Progress == nil
	})
	selected := multiReport(t, end).Selection
	if selected == nil || selected.Provider != copilotagent.ProviderID || selected.Model != "fake-copilot-1" || selected.Effort != "low" {
		t.Fatalf("the resumed Session changed its selection: %+v", selected)
	}
	if calls := f.Calls(t); len(calls) <= before {
		t.Fatal("the resumed Session did not use the recorded Copilot CLI")
	}
}

// After the Host restarts, a child start uses the role the Session saved: the
// child is bound to github-copilot / fake-copilot-1 / low, and the fake CLI
// receives that model and effort on its session.create. Nothing falls back to
// another connection (U21, U34).
func TestCopilotSavedRoleStartsAChildAfterAHostRestart(t *testing.T) {
	f := testcopilot.New(t)
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	cfg := copilotRouteConfiguration(t, f)
	f.Set(t, testcopilot.Config{Final: "child report"})
	directory := privateCLIDirectory(t)
	sessions := filepath.Join(directory, "sessions")
	modelFile := filepath.Join(directory, "subagent-model.json")
	scope := subagentModelScope{defaultFile: modelFile, sessionDirectory: sessions}
	saved := subagentModel{Version: 2, Roles: &subagentRoleModels{}}
	saved.setRole("lead", subagentModelChoice{Provider: copilotagent.ProviderID, Model: "fake-copilot-1", Effort: "low"})
	for _, file := range []string{modelFile, scope.file("copilot-child-restart")} {
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeSubagentModel(file, saved); err != nil {
			t.Fatal(err)
		}
	}
	// The first Host writes the Session; the second one, on the same session
	// directory and role file, is the one that starts the child.
	client, stopFirst := startMultiChildCLIWith(t, testCLI(t, true), cfg, directory, 2*time.Minute, "--subagent-model-file", modelFile)
	view, err := client.Open(t.Context(), host.Create, "copilot-child-restart")
	if err != nil {
		t.Fatal(err)
	}
	stopMultiSession(t, client, view)
	// The first Host lets go of the socket, so the restarted one owns it.
	stopFirst()
	restarted, stop := startMultiChildCLIWith(t, testCLI(t, true), cfg, directory, 2*time.Minute, "--subagent-model-file", modelFile)
	defer stop()
	resumed, err := restarted.Open(t.Context(), host.Resume, "copilot-child-restart")
	if err != nil {
		t.Fatal("the Copilot Session did not resume:", err)
	}
	control, err := restarted.WatchPermissions(t.Context(), "copilot-child-restart", resumed.Generation)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Cancel()
	setGatewayHumanMode(t, control, permission.FullAccess)
	// The restarted Host reads the saved role back, so the child start that
	// follows names the Copilot route without another choice.
	shown, err := modelExchange(t.Context(), restarted.Extension, modelRequest{Action: "subagent.providers", ID: "copilot-child-restart"})
	if err != nil {
		t.Fatal(err)
	}
	if role := shown.SubagentRoles["lead"]; role.Provider != copilotagent.ProviderID || role.Model != "fake-copilot-1" || role.Effort != "low" {
		t.Fatalf("the saved role did not come back: %+v", shown.SubagentRoles)
	}
	before := len(f.Openings(t))
	started, err := modelExchange(t.Context(), restarted.Extension, modelRequest{Action: "child.start", ID: "copilot-child-restart",
		Generation: resumed.Generation, InputID: "restart-child", Template: "lead", Task: "Report only."})
	if err != nil || started.Receipt == nil {
		t.Fatal("the child start after the restart failed:", err)
	}
	// The child runs on its own, so the test waits for its first Copilot CLI
	// request: it carries the saved model and effort.
	var child testcopilot.Opening
	waitInteractive(t, func() bool {
		opened := f.Openings(t)
		if len(opened) <= before {
			return false
		}
		child = opened[before]
		return true
	})
	if child.Model != "fake-copilot-1" || child.ReasoningEffort != "low" {
		t.Fatalf("the child's first Copilot CLI request = %+v", child)
	}
	// The child's Session records the same selection, and no other connection.
	handle := subagent.StartOperationID("copilot-child-restart", "restart-child")
	childID := subagent.ChildID("copilot-child-restart", handle)
	deadline := time.Now().Add(2 * time.Minute)
	for {
		read, e := subagent.ReadChild(t.Context(), sessions, childID, 0, 256)
		if e == nil {
			if read.Configuration != nil && read.Configuration.Runtime != nil {
				if selected := sessionstore.SelectionFromConfiguration(read.Configuration.Runtime); selected != nil {
					if selected.Provider != copilotagent.ProviderID || selected.Model != "fake-copilot-1" || selected.Effort != "low" {
						t.Fatalf("the child's recorded selection = %+v", selected)
					}
					break
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the child Session did not record its selection: %v", e)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
