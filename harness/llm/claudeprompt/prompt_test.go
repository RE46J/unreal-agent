package claudeprompt

import (
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

func message(id string, role llm.Role, text string) llm.Item {
	return llm.Item{ProviderID: id, Type: llm.ItemMessage, Data: llm.Message{Role: role, Text: text}}
}

// history has a Claude turn, a Copilot turn with its own tool call, a turn
// another model answered, and the new user input.
func history() []llm.Item {
	return []llm.Item{
		message("", llm.RoleUser, "first ask"),
		message(ItemPrefix+"a", llm.RoleAssistant, "claude answer"),
		message("", llm.RoleUser, "second ask"),
		{ProviderID: CopilotItemPrefix + "call", Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "c1", Name: "bash", Arguments: `{"command":"ls"}`}},
		{Type: llm.ItemToolResult, Data: llm.ToolResult{CallID: "c1", Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: "file.txt"}}}},
		message(CopilotItemPrefix+"m/1", llm.RoleAssistant, "copilot answer"),
		message("", llm.RoleUser, "third ask"),
		message("other/x", llm.RoleAssistant, "other answer"),
		message("", llm.RoleUser, "new ask"),
	}
}

func TestPlanIsPlanForClaude(t *testing.T) {
	input := history()
	input[2].ClaudeResumeBoundary = true
	if got, want := Plan(input), PlanFor(input, ItemPrefix, true); got != want {
		t.Fatalf("Plan = %#v\nPlanFor(claude) = %#v", got, want)
	}
}

func TestPlanForCopilotResumesAfterCopilotItems(t *testing.T) {
	input := history()
	plan := PlanFor(input, CopilotItemPrefix, false)
	if !plan.Resume {
		t.Fatal("Copilot items did not mark a resumable conversation")
	}
	want := "Conversation in Unreal Agent that you have not seen yet (it already happened; use it as context):\n\n" +
		"[user] third ask\n\n[assistant] other answer\n\nNew message:\nnew ask"
	if plan.New != want {
		t.Fatalf("New = %q\nwant %q", plan.New, want)
	}
	// The full prompt still renders Claude's turn; the Copilot call's own
	// result is left out because the CLI's conversation holds it.
	wantFull := "Conversation in Unreal Agent that you have not seen yet (it already happened; use it as context):\n\n" +
		"[user] first ask\n\n[assistant] claude answer\n\n[user] second ask\n\n[tool call] bash {\"command\":\"ls\"}\n\n" +
		"[assistant] copilot answer\n\n[user] third ask\n\n[assistant] other answer\n\nNew message:\nnew ask"
	if plan.Full != wantFull {
		t.Fatalf("Full = %q\nwant %q", plan.Full, wantFull)
	}
}

func TestPlanForCopilotIgnoresClaudeMarks(t *testing.T) {
	input := []llm.Item{
		message("", llm.RoleUser, "first ask"),
		message(ItemPrefix+"a", llm.RoleAssistant, "claude answer"),
		message("", llm.RoleUser, "new ask"),
	}
	input[1].ClaudeResumeBoundary = true
	plan := PlanFor(input, CopilotItemPrefix, false)
	if plan.Resume || plan.New != plan.Full {
		t.Fatalf("Claude's items or resume boundary resumed a Copilot conversation: %#v", plan)
	}
	if claude := Plan(input); !claude.Resume || claude.New != "new ask" {
		t.Fatalf("Claude's own plan changed: %#v", claude)
	}
}
