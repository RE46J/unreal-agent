//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/copilotagent"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/internal/testcopilot"
)

// copilotSearchPATH puts the synthetic CLI first on PATH for the given HOME, so
// the Host's own search finds only it.
func copilotSearchPATH(t *testing.T, f *testcopilot.Fixture, home string) func(string) string {
	t.Helper()
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	return func(key string) string {
		switch key {
		case "PATH":
			return f.Directory
		case "HOME":
			return home
		}
		return ""
	}
}

// copilotListedRow returns the Copilot row /model lists.
func copilotListedRow(t *testing.T, providers []modelcatalog.Provider) modelcatalog.Provider {
	t.Helper()
	i := slices.IndexFunc(providers, func(p modelcatalog.Provider) bool { return p.ID == copilotagent.ProviderID })
	if i < 0 {
		t.Fatalf("/model does not list the Copilot connection at all: %+v", providers)
	}
	return providers[i]
}

// copilotWaitRuntime is a Session's runtime config over the registry the
// Host's own search writes to.
func copilotWaitRuntime(t *testing.T, cfg serveConfiguration, live *agentrunner.DiscoveredBackends) agentrunner.RuntimeConfig {
	t.Helper()
	registry, err := registeredProviders(cfg.Runtime, nil)
	if err != nil {
		t.Fatal(err)
	}
	return agentrunner.RuntimeConfig{Identity: cfg.Runtime, Providers: registry, Discovered: live, SessionDirectory: t.TempDir(),
		Credentials: credential.ResolverFunc(func(context.Context, credential.Reference) (credential.Material, error) {
			return credential.Material{}, nil
		}),
		Catalogs: map[string]func(context.Context) (modelcatalog.Catalog, error){}}
}

// copilotWaitOwner opens a real Session so the child resolver can read its
// capability policy and recorded selection.
func copilotWaitOwner(t *testing.T, c agentrunner.RuntimeConfig, id session.ID) *host.Session {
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
	owner, err := h.Create(t.Context(), host.Options{ID: id, Configuration: raw, Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatal(err)
	}
	return owner
}

// copilotChildTemplate is the lead template a child start of the Copilot route
// begins from.
func copilotChildTemplate(t *testing.T, c agentrunner.RuntimeConfig) subagent.Template {
	t.Helper()
	_, raw, err := agentrunner.NewRuntimeFactory(c)
	if err != nil {
		t.Fatal(err)
	}
	return subagent.Template{Workspace: c.Identity.Workspace, Runtime: raw,
		Policy:  permission.Config{Tools: tool.StaticNames(), FilesystemUnrestricted: true, NetworkUnrestricted: true, ProcessMode: permission.ProcessUnrestricted},
		Default: &subagent.RuntimeRequest{Provider: "openai-codex", Model: leadModel, Effort: "high"}}
}

// A Copilot CLI that is missing, signed out or of another protocol is listed by
// /model with its closed reason and the fix, and never as a choice. Signing in
// and searching again clears the reason and makes the route selectable (U21).
func TestCopilotModelListSaysWhyTheRouteIsUnavailable(t *testing.T) {
	f := testcopilot.New(t)
	home := t.TempDir()
	getenv := copilotSearchPATH(t, f, home)
	for _, tc := range []struct {
		name    string
		config  testcopilot.Config
		missing bool
		reason  modelcatalog.AvailabilityReason
		hint    []string
	}{
		{name: "missing-cli", missing: true, reason: modelcatalog.CLIMissing,
			hint: []string{"GitHub Copilot CLI をインストール", "copilot を起動して /login"}},
		{name: "signed-out", config: testcopilot.Config{SignedOut: true}, reason: modelcatalog.AuthRequired,
			hint: []string{"copilot を起動して /login でログインしてください"}},
		{name: "old-protocol", config: testcopilot.Config{Protocol: 3}, reason: modelcatalog.CLIMissing,
			hint: []string{"copilot update"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.Set(t, tc.config)
			search := getenv
			if tc.missing {
				search = func(key string) string {
					if key == "HOME" {
						return home
					}
					return ""
				}
			}
			live := &agentrunner.DiscoveredBackends{}
			wait := discoverCopilotInBackground(t.Context(), serveConfiguration{}, live, search, io.Discard)
			if wait == nil {
				t.Fatal("the background search was not started")
			}
			wait()
			if _, registered := live.Lookup(copilotagent.ProviderID); registered {
				t.Fatal("an unusable CLI was registered")
			}
			cfg := codexServeConfiguration(t.TempDir(), "https://codex.invalid")
			runtime := copilotWaitRuntime(t, cfg, live)
			row := copilotListedRow(t, modelUI{runtime: runtime}.providers(t.Context()))
			if row.Reason != tc.reason {
				t.Fatalf("/model's Copilot reason = %q, want %q", row.Reason, tc.reason)
			}
			wantAvailability := "unavailable"
			if tc.reason == modelcatalog.AuthRequired {
				wantAvailability = "auth required"
			}
			if row.Availability != wantAvailability || row.Catalog.Available || len(row.Catalog.Models) != 0 {
				t.Fatalf("/model's Copilot row = %+v", row)
			}
			hint := row.Reason.ProviderHint(copilotagent.ProviderID)
			for _, want := range tc.hint {
				if !strings.Contains(hint, want) {
					t.Fatalf("the Copilot hint %q lacks %q", hint, want)
				}
			}
			// Signing in and searching again clears the reason and offers the route.
			f.Set(t, testcopilot.Config{})
			wait = discoverCopilotInBackground(t.Context(), serveConfiguration{}, live, getenv, io.Discard)
			if wait == nil {
				t.Fatal("the second search was not started")
			}
			wait()
			if _, registered := live.Lookup(copilotagent.ProviderID); !registered {
				t.Fatal("the signed-in CLI was not registered by the second search")
			}
			if _, failed := live.Unavailable()[copilotagent.ProviderID]; failed {
				t.Fatal("the reason stayed after the route registered")
			}
			row = copilotListedRow(t, modelUI{runtime: runtime}.providers(t.Context()))
			if row.Availability != "available" || row.Reason != "" || !row.Catalog.Available {
				t.Fatalf("/model still hides the signed-in route: %+v", row)
			}
		})
	}
}

// The machine-readable status keeps its two rows: the reason /model shows is
// not a status row (U21).
func TestCopilotReasonIsNotAProvidersRow(t *testing.T) {
	f := testcopilot.New(t)
	getenv := copilotSearchPATH(t, f, t.TempDir())
	f.Set(t, testcopilot.Config{SignedOut: true})
	live := &agentrunner.DiscoveredBackends{}
	wait := discoverCopilotInBackground(t.Context(), serveConfiguration{}, live, getenv, io.Discard)
	if wait == nil {
		t.Fatal("the background search was not started")
	}
	wait()
	if _, failed := live.Unavailable()[copilotagent.ProviderID]; !failed {
		t.Fatal("the signed-out search left no reason")
	}
	o, err := parseLaunchOptions([]string{"--bootstrap-claude-binary", filepath.Join(t.TempDir(), "no-claude"), "--bootstrap-codex-disabled"}, io.Discard, getenv)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := bootstrapRuntime(t.Context(), o, chooseInitialProvider(io.Discard), getenv)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.providerStatuses) != 2 {
		t.Fatalf("the status rows = %+v", cfg.providerStatuses)
	}
	if slices.ContainsFunc(cfg.providerStatuses, func(p modelcatalog.Provider) bool { return p.ID == copilotagent.ProviderID }) {
		t.Fatal("the /model reason became a status row")
	}
}

// A child start that arrives while the Host is still looking for the Copilot
// CLI waits for that search and then runs on the route the search registered
// (U21, U15). Only the search's end is waited for.
func TestCopilotChildStartWaitsForTheSearchInFlight(t *testing.T) {
	f := testcopilot.New(t)
	getenv := copilotSearchPATH(t, f, t.TempDir())
	// The CLI stalls long enough that a child start arrives inside the search.
	f.Set(t, testcopilot.Config{DelayMS: 1000})
	live := &agentrunner.DiscoveredBackends{}
	wait := discoverCopilotInBackground(t.Context(), serveConfiguration{}, live, getenv, io.Discard)
	if wait == nil {
		t.Fatal("the background search was not started")
	}
	defer wait()
	if _, registered := live.Lookup(copilotagent.ProviderID); registered {
		t.Fatal("the route was registered before its search ran")
	}
	cfg := codexServeConfiguration(t.TempDir(), "https://codex.invalid")
	runtime := copilotWaitRuntime(t, cfg, live)
	owner := copilotWaitOwner(t, runtime, "copilot-wait")
	chosen, err := childRuntimeResolverForLayer(runtime, subagentModelScope{}, "main")(t.Context(), owner,
		"lead", copilotChildTemplate(t, runtime), &subagent.RuntimeRequest{Provider: copilotagent.ProviderID, Model: "fake-copilot-1"})
	if err != nil {
		t.Fatalf("the child start did not wait for the search: %v", err)
	}
	selected := sessionstore.SelectionFromConfiguration(chosen.Runtime)
	if selected == nil || selected.Provider != copilotagent.ProviderID || selected.Model != "fake-copilot-1" {
		t.Fatalf("the child's runtime = %+v", selected)
	}
}

// A signed-out CLI still fails the child start after the wait: waiting never
// turns into another connection, and the error is the one a start without a
// search in flight gives (U21).
func TestCopilotChildStartWaitsThenFailsLikeBefore(t *testing.T) {
	f := testcopilot.New(t)
	getenv := copilotSearchPATH(t, f, t.TempDir())
	f.Set(t, testcopilot.Config{SignedOut: true, DelayMS: 1000})
	live := &agentrunner.DiscoveredBackends{}
	wait := discoverCopilotInBackground(t.Context(), serveConfiguration{}, live, getenv, io.Discard)
	if wait == nil {
		t.Fatal("the background search was not started")
	}
	defer wait()
	cfg := codexServeConfiguration(t.TempDir(), "https://codex.invalid")
	runtime := copilotWaitRuntime(t, cfg, live)
	owner := copilotWaitOwner(t, runtime, "copilot-wait-signed-out")
	request := &subagent.RuntimeRequest{Provider: copilotagent.ProviderID, Model: "fake-copilot-1"}
	_, err := childRuntimeResolverForLayer(runtime, subagentModelScope{}, "main")(t.Context(), owner,
		"lead", copilotChildTemplate(t, runtime), request)
	var failure *subagent.RuntimeError
	if !errors.As(err, &failure) || failure.Code != "provider_unavailable" {
		t.Fatalf("the refused child start = %v", err)
	}
	// The same start with nothing being searched reports the same code.
	quiet := &agentrunner.DiscoveredBackends{}
	quietRuntime := copilotWaitRuntime(t, cfg, quiet)
	quietOwner := copilotWaitOwner(t, quietRuntime, "copilot-no-search")
	if _, err = childRuntimeResolverForLayer(quietRuntime, subagentModelScope{}, "main")(t.Context(), quietOwner,
		"lead", copilotChildTemplate(t, quietRuntime), request); !errors.As(err, &failure) || failure.Code != "provider_unavailable" {
		t.Fatalf("the start without a search = %v", err)
	}
}

// Stopping the Host ends both the search and a wait on it, and the search
// leaves no route behind (U15, U21).
func TestCopilotSearchWaitEndsWithTheHost(t *testing.T) {
	f := testcopilot.New(t)
	getenv := copilotSearchPATH(t, f, t.TempDir())
	f.Set(t, testcopilot.Config{DelayMS: 3000})
	live := &agentrunner.DiscoveredBackends{}
	searchCtx, cancel := context.WithCancel(t.Context())
	wait := discoverCopilotInBackground(searchCtx, serveConfiguration{}, live, getenv, io.Discard)
	if wait == nil {
		t.Fatal("the background search was not started")
	}
	waitInteractive(t, func() bool { return len(f.Calls(t)) > 0 })
	cfg := codexServeConfiguration(t.TempDir(), "https://codex.invalid")
	runtime := copilotWaitRuntime(t, cfg, live)
	owner := copilotWaitOwner(t, runtime, "copilot-wait-stopped")
	refused := make(chan error, 1)
	go func() {
		_, err := childRuntimeResolverForLayer(runtime, subagentModelScope{}, "main")(t.Context(), owner,
			"lead", copilotChildTemplate(t, runtime), &subagent.RuntimeRequest{Provider: copilotagent.ProviderID, Model: "fake-copilot-1"})
		refused <- err
	}()
	select {
	case err := <-refused:
		t.Fatalf("the child start returned before the search ended: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	waited := make(chan struct{})
	go func() { wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(30 * time.Second):
		t.Fatal("the search outlived the Host")
	}
	var failure *subagent.RuntimeError
	if err := <-refused; !errors.As(err, &failure) || failure.Code != "provider_unavailable" {
		t.Fatalf("the child start after the Host stopped = %v", err)
	}
	if _, registered := live.Lookup(copilotagent.ProviderID); registered {
		t.Fatal("a cancelled search registered the route")
	}
	// The next start does not wait: the search is over.
	if err := runtime.AwaitDiscovery(t.Context(), copilotagent.ProviderID); err != nil {
		t.Fatalf("the route still waits after the Host stopped: %v", err)
	}
}
