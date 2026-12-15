//go:build linux || darwin

package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/copilotagent"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/internal/testcopilot"
)

// A Copilot CLI that was signed in when its search registered the route and was
// signed out afterwards answers the next check with external_reauth_required.
// /model then lists the route as auth required with the login fix, and the
// closed reason is copilotagent's own code (backends.go), not another route's
// (U21).
func TestCopilotModelListSaysAuthRequiredAfterSignOut(t *testing.T) {
	f := testcopilot.New(t)
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	// The registration is the one the background search writes: the CLI's
	// runtime, its catalog and its check.
	catalog := &copilotCatalog{binary: f.Binary}
	live := &agentrunner.DiscoveredBackends{}
	live.Register(agentrunner.DiscoveredBackend{Runtime: agentrunner.ProviderRuntime{
		Provider: copilotSelection(), Copilot: &copilotagent.Config{Binary: f.Binary}},
		Catalog: catalog.read, Check: catalog.check})
	ui := modelUI{runtime: agentrunner.RuntimeConfig{Discovered: live}}

	// While the CLI is signed in the route is available with its catalog.
	row := copilotListedRow(t, ui.providers(t.Context()))
	if row.Availability != "available" || row.Reason != "" || !row.Catalog.Available {
		t.Fatalf("the signed-in route = %+v", row)
	}
	// Signing out afterwards is the CLI answering for itself on the next read.
	f.Set(t, testcopilot.Config{SignedOut: true})
	if _, err := catalog.read(t.Context(), true); err == nil {
		t.Fatal("the signed-out CLI still read a catalog")
	}
	row = copilotListedRow(t, ui.providers(t.Context()))
	if row.Availability != "auth required" || row.Reason != modelcatalog.AuthRequired {
		t.Fatalf("the signed-out route = %+v", row)
	}
	if row.Catalog.Available || len(row.Catalog.Models) != 0 {
		t.Fatalf("a signed-out route still offers a catalog: %+v", row.Catalog)
	}
	hint := row.Reason.ProviderHint(copilotagent.ProviderID)
	if !strings.Contains(hint, "copilot を起動して /login でログインしてください") {
		t.Fatalf("the hint = %q", hint)
	}
	// The reason is copilotagent's closed code, as backends.go reads it.
	var failure *copilotagent.Error
	if err := ui.runtime.CheckProvider(t.Context(), copilotagent.ProviderID); !errors.As(err, &failure) || failure.Code != "external_reauth_required" {
		t.Fatalf("the CLI's refusal = %v", err)
	}
	// Signing in again clears the reason, so the row is a state, not a verdict.
	f.Set(t, testcopilot.Config{})
	if _, err := catalog.read(t.Context(), true); err != nil {
		t.Fatalf("the signed-in CLI was not read again: %v", err)
	}
	if row = copilotListedRow(t, ui.providers(t.Context())); row.Availability != "available" || row.Reason != "" || !row.Catalog.Available {
		t.Fatalf("the signed-in route did not come back: %+v", row)
	}
}

// copilotSelection is the registration a signed-in Copilot CLI search writes.
func copilotSelection() provider.Selection {
	return provider.Selection{Version: 1, Provider: copilotagent.ProviderID, Model: provider.Model{ID: "fake-copilot-1"},
		Auth: credential.Reference{Provider: copilotagent.ProviderID, Method: credential.OAuth, ID: "external-copilot-cli"}, MaxAttempts: 2, Source: "synthetic Copilot CLI"}
}
