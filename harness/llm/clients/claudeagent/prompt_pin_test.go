package claudeagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// The system prompt Unreal appends for Claude is pinned byte for byte in
// testdata/appended-prompt. The files were written by the code before the
// delegation guidance moved to a package shared with the Copilot CLI route
// (2026-12-07). After an intended change, rewrite them with
// CLAUDEAGENT_PIN_UPDATE=1 go test -run Pinned.
const pinUpdateEnv = "CLAUDEAGENT_PIN_UPDATE"

func pinnedPrompt(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "appended-prompt", name+".txt")
	if os.Getenv(pinUpdateEnv) != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s: the appended prompt changed (%d bytes, pinned %d)\n got: %q\nwant: %q", name, len(got), len(want), got, string(want))
	}
}

const (
	pinnedCLI    = "/opt/unreal-agent/bin/unreal-agent"
	pinnedSpaced = "/home/user/Unreal Agent/bin/unreal-agent"
)

var pinnedTemplates = []string{"lead", "worker-low", "worker-max", "collector"}

func pinnedRoles(available bool) []SubagentRole {
	return []SubagentRole{
		{Role: "lead", Provider: "openai-codex", Model: "gpt-6.2-sol", Effort: "max", Templates: []string{"lead"}, Available: available},
		{Role: "worker", Provider: "claude", Model: "claude-opus-5-5", Templates: []string{"worker-low", "worker-max"}, Available: available},
		{Role: "collector", Provider: "opencode-go", Model: "kimi-k2", Effort: "low", Templates: []string{"collector"}, Available: false},
	}
}

func TestAppendedPromptIsPinned(t *testing.T) {
	claude := func() SubagentModels {
		return SubagentModels{Family: "Claude", Lead: "claude-opus-5-5", Collector: "claude-sonnet-5-5"}
	}
	oneModel := func() SubagentModels { return SubagentModels{Family: "GPT", Lead: "gpt-6.2-sol"} }
	for _, c := range []struct {
		name, mode string
		subagents  SubagentCLI
	}{
		{"none", "", SubagentCLI{}},
		{"main-gpt", "Full Access", SubagentCLI{Binary: pinnedCLI, Socket: "/run/unreal.sock", Templates: pinnedTemplates}},
		{"main-gpt-read-only", "Read Only", SubagentCLI{Binary: pinnedCLI, Templates: pinnedTemplates}},
		{"main-gpt-lead-override", "Full Access", SubagentCLI{Binary: pinnedCLI, Templates: pinnedTemplates, LeadModel: "gpt-6.3-sol", LeadEffort: "xhigh"}},
		{"main-claude-models", "Full Access", SubagentCLI{Binary: pinnedCLI, Templates: pinnedTemplates, Models: claude}},
		{"main-one-model", "Full Access", SubagentCLI{Binary: pinnedCLI, Templates: pinnedTemplates, Models: oneModel}},
		{"main-unavailable", "Full Access", SubagentCLI{SettingsCommand: pinnedCLI, ContextCommand: pinnedCLI}},
		{"main-commands", "Ask for Approval", SubagentCLI{Binary: pinnedCLI, Templates: pinnedTemplates, SettingsCommand: pinnedCLI, ContextCommand: pinnedCLI}},
		{"main-spaced", "Full Access", SubagentCLI{Binary: pinnedSpaced, Templates: pinnedTemplates, SettingsCommand: pinnedSpaced, ContextCommand: pinnedSpaced}},
		{"main-roles", "Full Access", SubagentCLI{Binary: pinnedCLI, SettingsCommand: pinnedCLI, ContextCommand: pinnedCLI, RoleChoices: pinnedRoles(true)}},
		{"child", "Full Access", SubagentCLI{ChildCommand: pinnedCLI, Binary: pinnedCLI, Templates: []string{"worker-low", "collector"}}},
		{"child-no-binary", "Full Access", SubagentCLI{ChildCommand: pinnedCLI}},
		{"child-roles", "Full Access", SubagentCLI{ChildCommand: pinnedCLI, Binary: pinnedCLI, RoleChoices: pinnedRoles(true)}},
		{"child-spaced", "Read Only", SubagentCLI{ChildCommand: pinnedSpaced, Binary: pinnedSpaced, Templates: []string{"worker-low"}}},
	} {
		pinnedPrompt(t, c.name, appendedPrompt(c.mode, c.subagents))
	}
}

// The prompt Claude Code receives also carries the window note and the roles
// and availability resolved for the turn.
func TestLaunchPromptIsPinned(t *testing.T) {
	for _, c := range []struct {
		name      string
		window    bool
		session   string
		subagents SubagentCLI
	}{
		{"run-roles", false, "session-1", SubagentCLI{Binary: pinnedCLI, Socket: "/run/unreal.sock", SettingsCommand: pinnedCLI, ContextCommand: pinnedCLI,
			Roles: func(context.Context) []SubagentRole { return pinnedRoles(true) }}},
		{"run-roles-window", true, "session-1", SubagentCLI{Binary: pinnedCLI, Socket: "/run/unreal.sock", SettingsCommand: pinnedCLI, ContextCommand: pinnedCLI,
			Roles: func(context.Context) []SubagentRole { return pinnedRoles(true) }}},
		{"run-roles-unavailable-window", true, "session-1", SubagentCLI{Binary: pinnedCLI, Socket: "/run/unreal.sock", SettingsCommand: pinnedCLI, ContextCommand: pinnedCLI,
			Roles: func(context.Context) []SubagentRole { return pinnedRoles(false) }}},
		{"run-legacy-unavailable", false, "session-1", SubagentCLI{Binary: pinnedCLI, Socket: "/run/unreal.sock", Templates: pinnedTemplates,
			Available: func(context.Context) bool { return false }}},
		{"run-no-session-window", true, "", SubagentCLI{Binary: pinnedCLI, Socket: "/run/unreal.sock", Templates: pinnedTemplates, ContextCommand: pinnedCLI}},
	} {
		h := newHarness(t, "echo")
		h.client.config.Subagents = c.subagents
		request := llm.Request{Model: llm.Model{ID: "opus"}, Input: []llm.Item{user("Change hello to goodbye.")}}
		if c.window {
			request.Window = &llm.ConversationWindow{Boundary: "window-1"}
		}
		if _, err := h.client.Respond(t.Context(), request, llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: c.session}, Tools: h.tools}); err != nil {
			t.Fatal(c.name, err)
		}
		_, prompt, ok := strings.Cut(read(t, h.args), "\n--append-system-prompt\n")
		if !ok {
			t.Fatal(c.name, "no --append-system-prompt")
		}
		pinnedPrompt(t, c.name, prompt)
	}
}
