package provider

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/copilotagent"
)

func copilotSelection() Selection {
	return Selection{Version: 1, Provider: copilotagent.ProviderID, Model: Model{ID: "fake-copilot-1"}, Auth: credential.Reference{Provider: copilotagent.ProviderID, Method: credential.OAuth, ID: "external-copilot-cli"}, MaxAttempts: 2, Source: "test catalog"}
}

// The Copilot CLI is registered as its own route with the CLI's login, no API
// key, no idle maintenance and the shared window prompt (U21, U32).
func TestCopilotDescriptorIsRegistered(t *testing.T) {
	t.Parallel()
	registry, err := New(Defaults(map[string][]Model{copilotagent.ProviderID: {{ID: "fake-copilot-1"}}})...)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := registry.entries[copilotagent.ProviderID]
	if !ok {
		t.Fatal("github-copilot is not registered")
	}
	if !d.LocalProcess || !d.ExternalAuth || d.IdleMaintenance || !d.CatalogModels {
		t.Fatalf("descriptor = %+v", d)
	}
	if len(d.AuthMethods) != 1 || d.AuthMethods[0] != credential.OAuth {
		t.Fatalf("auth methods = %+v", d.AuthMethods)
	}
	if d.WindowPrompt == nil {
		t.Fatal("no window prompt")
	}
	if registry.RequiresResolver(copilotSelection()) {
		t.Fatal("the route asked for credential material")
	}
	// The tool capability follows the configured binary, as Claude's does.
	build := BuildConfig{Selection: copilotSelection()}
	if registry.SupportsRuntimeTools(build) {
		t.Fatal("tools offered without a CLI")
	}
	build.CopilotAgent = copilotagent.Config{Binary: filepath.Join(t.TempDir(), "copilot")}
	if !registry.SupportsRuntimeTools(build) {
		t.Fatal("tools not offered with a CLI")
	}
}

// The CLI's own short reason reaches the user, as Claude Code's does.
func TestCopilotErrorReachesTheUser(t *testing.T) {
	t.Parallel()
	registry, err := New(Defaults(map[string][]Model{copilotagent.ProviderID: {{ID: "fake-copilot-1"}}})...)
	if err != nil {
		t.Fatal(err)
	}
	selection := copilotSelection()
	client, _, err := registry.Build(BuildConfig{Selection: selection, CopilotAgent: copilotagent.Config{
		Binary:    filepath.Join(t.TempDir(), "missing-copilot"),
		Directory: t.TempDir(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, err = client.Respond(context.Background(), llm.Request{Model: llm.Model{ID: "fake-copilot-1"}}, llm.RequestOptions{})
	var failure *copilotagent.Error
	if !errors.As(err, &failure) || failure.Code != "results_required" {
		t.Fatalf("error = %v", err)
	}
	var claude *claudeagent.Error
	if errors.As(err, &claude) {
		t.Fatal("the Copilot failure was classified as Claude's")
	}
}
