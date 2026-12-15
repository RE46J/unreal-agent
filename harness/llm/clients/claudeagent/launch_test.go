package claudeagent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/tool/observed"
)

func TestAncestorInstructionsExcludeOnlyExistingFilesAboveWorkspace(t *testing.T) {
	home := t.TempDir()
	workspace := filepath.Join(home, ".claude", "workspace")
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, dir := range []string{home, filepath.Dir(workspace), workspace} {
		for _, name := range []string{"AGENTS.md", "CLAUDE.md", "CLAUDE.local.md"} {
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte("instructions"), 0600); err != nil {
				t.Fatal(err)
			}
			files = append(files, path)
		}
	}
	// A directory with an instruction filename is not an instruction file.
	if err := os.Remove(filepath.Join(home, "CLAUDE.local.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, "CLAUDE.local.md"), 0700); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(home, ".claude", "CLAUDE.md")
	for _, root := range []string{workspace, workspace + string(filepath.Separator)} {
		settings := ancestorInstructionSettings(root, []string{"HOME=" + home})
		var decoded struct {
			Excludes []string `json:"claudeMdExcludes"`
		}
		if err := json.Unmarshal([]byte(settings), &decoded); err != nil {
			t.Fatal(err)
		}
		for _, path := range decoded.Excludes {
			info, err := os.Stat(path)
			if !filepath.IsAbs(path) || path == global || filepath.Dir(path) == workspace || err != nil || !info.Mode().IsRegular() {
				t.Fatal("invalid instruction exclusion", path, err)
			}
		}
		for _, path := range files {
			info, _ := os.Stat(path)
			want := filepath.Dir(path) != workspace && path != global && info.Mode().IsRegular()
			if slices.Contains(decoded.Excludes, path) != want {
				t.Fatalf("exclusion %s = %t, want %t", path, !want, want)
			}
		}
	}
	if got := ancestorInstructionSettings(string(filepath.Separator), nil); got != "" {
		t.Fatal("filesystem root has no ancestor instructions", got)
	}
}

func TestLaunchKeepsProjectInstructionsNativeAndEnablesOnlyMeasuredTools(t *testing.T) {
	h := newHarness(t, "echo")
	const marker = "PROJECT_INSTRUCTIONS_MUST_NOT_BE_APPENDED"
	if err := os.WriteFile(filepath.Join(h.workspace, "AGENTS.md"), []byte(strings.Repeat(marker, 1000)), 0600); err != nil {
		t.Fatal(err)
	}
	parentInstructions := filepath.Join(filepath.Dir(h.workspace), "CLAUDE.local.md")
	if err := os.WriteFile(parentInstructions, []byte("parent instructions"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.respond(t.Context()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(h.args)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(string(data), "\n")
	for _, flag := range []string{"--tools", "--disallowedTools", "--append-system-prompt", "--settings"} {
		i := slices.Index(args, flag)
		if i < 0 || i+1 >= len(args) {
			t.Fatal("missing launch argument", flag)
		}
		switch flag {
		case "--tools":
			if args[i+1] != enabledTools {
				t.Fatal(args[i+1])
			}
		case "--disallowedTools":
			if args[i+1] != "Agent,Task" {
				t.Fatal(args[i+1])
			}
		case "--append-system-prompt":
			if strings.Contains(args[i+1], marker) {
				t.Fatal("duplicated project instructions")
			}
		case "--settings":
			var settings struct {
				Excludes []string          `json:"claudeMdExcludes"`
				Env      map[string]string `json:"env"`
			}
			if err := json.Unmarshal([]byte(args[i+1]), &settings); err != nil || !slices.Contains(settings.Excludes, parentInstructions) ||
				settings.Env[disableAutoCompactEnv] != "1" || settings.Env[disableCompactEnv] != "1" {
				t.Fatal(args[i+1], err)
			}
		}
	}
	if slices.Contains(args, "--disable-slash-commands") || slices.Contains(args, "--autocompact") {
		t.Fatal("unexpected Claude Code flags", args)
	}
	for _, disabled := range []string{"Agent", "Task", "Monitor", "AskUserQuestion"} {
		if slices.Contains(strings.Split(enabledTools, ","), disabled) {
			t.Fatal(disabled)
		}
	}
}

func TestLaunchDelegationTracksProviderAvailabilityEachTurn(t *testing.T) {
	h := newHarness(t, "echo")
	available := false
	h.client.config.Subagents = SubagentCLI{Binary: "/opt/unreal-agent", Socket: "/run/unreal.sock", Templates: []string{"lead"}, Available: func(context.Context) bool { return available }}
	for _, ready := range []bool{false, true, false} {
		available = ready
		if _, err := h.respond(t.Context()); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(h.args)
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Split(string(data), "\n")
		tools := args[slices.Index(args, "--tools")+1]
		prompt := string(data)
		if slices.Contains(strings.Split(tools, ","), "Agent") || flagValue(args, "--disallowedTools") != "Agent,Task" || strings.Contains(prompt, "/model refresh after signing in") == ready || strings.Contains(prompt, "Templates: lead") != ready {
			t.Fatalf("available=%t tools=%s prompt=%s", ready, tools, prompt)
		}
	}
}

func TestGateDeniesForegroundAndBackgroundDelegation(t *testing.T) {
	var a approver
	for _, name := range []string{"Agent", "Task"} {
		for _, input := range []jsontext.Value{
			jsontext.Value(`{"description":"d","prompt":"p","model":"fable","run_in_background":true}`),
			jsontext.Value(`{"prompt":"p","run_in_background":false}`),
		} {
			answer := a.gate(t.Context(), hookInput{ToolName: name, ToolInput: input})
			out, _ := answer["hookSpecificOutput"].(map[string]any)
			reason, _ := out["permissionDecisionReason"].(string)
			if out["permissionDecision"] != "deny" || !strings.Contains(reason, "SubagentStart") || out["updatedInput"] != nil {
				t.Fatalf("%s %s: %v", name, input, answer)
			}
		}
	}
}

// A one-stage read or search inside the workspace is denied at the gate with
// the file tools named, before Claude Code runs it (2-1). The Host's own
// commands and every other command pass as they did, and the refused call is
// not handed back to Unreal's shell (U22): markDenied runs for the gate's deny.
func TestGateAnswersWorkspaceReadsWithoutRunningThem(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.go", "go.mod"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("text\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const cli = "/opt/unreal/bin/unreal"
	a := approver{cli: cli, dir: dir}
	for _, command := range []string{"cat a.go", "grep -rn text", "sed -n '1,20p' a.go", "cd " + dir + " && cat go.mod", "rg -n text", "find . -name '*.go'"} {
		input, _ := json.Marshal(map[string]string{"command": command})
		out, _ := a.gate(t.Context(), hookInput{ToolName: "Bash", ToolInput: input})["hookSpecificOutput"].(map[string]any)
		if out["permissionDecision"] != "deny" || out["permissionDecisionReason"] != permission.WorkspaceReadMessage(workspaceReadAnswer) {
			t.Fatalf("%q: %v", command, out)
		}
	}
	for _, command := range []string{"git log --oneline -5", "go test ./harness/", "cat /etc/hostname", "grep -c text a.go", "ls", "head -n 5 go.mod | cat", cli + " subagent wait H", cli + " state show"} {
		input, _ := json.Marshal(map[string]string{"command": command})
		answer := a.gate(t.Context(), hookInput{ToolName: "Bash", ToolInput: input})
		if out, ok := answer["hookSpecificOutput"].(map[string]any); ok && out["permissionDecision"] == "deny" && out["permissionDecisionReason"] == permission.WorkspaceReadMessage(workspaceReadAnswer) {
			t.Fatalf("%q was answered with the file tools", command)
		}
	}
}

// The gate's deny is Unreal's, so U22 leaves the call alone and Unreal never
// runs the command a second time in its own shell.
func TestWorkspaceReadDenyIsNotHandedBackToUnrealShell(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("text\n"), 0600); err != nil {
		t.Fatal(err)
	}
	round := newTurn(t.Context(), func() {}, llm.RequestOptions{}, &writer{w: io.Discard}, observed.NewResults(), &approver{dir: dir}, dir, "session")
	input, _ := json.Marshal(map[string]string{"command": "cat a.go"})
	round.hook("gate", gateHook, hookInput{ToolName: "Bash", ToolInput: input, ToolUseID: "toolu_read"})
	round.mu.Lock()
	denied, refused := round.denied["toolu_read"], round.refused["toolu_read"]
	round.mu.Unlock()
	if !denied || refused {
		t.Fatalf("denied=%v refused=%v: the gate's deny must be Unreal's alone", denied, refused)
	}
}
