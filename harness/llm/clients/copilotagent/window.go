package copilotagent

import (
	"context"
	"crypto/sha256"
	"strings"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/claudeprompt"
)

// itemPrefix marks the history items this adapter produced. The CLI's own
// conversation already holds them, so a later turn sends only what came after.
const itemPrefix = claudeprompt.CopilotItemPrefix

// windowNote tells the model what a window's first prompt is.
const windowNote = "Use recorded tool calls and results as conversation history. Continue the user's work from the next unfinished step."

type promptPlan struct {
	resume bool   // the CLI's conversation holds the earlier items
	prompt string // what to send
	full   string // what a new conversation needs: all earlier context
}

// planPrompt is the plan without a window. Claude Code's resume boundary
// marks its own transcript, not this one.
func planPrompt(input []llm.Item) promptPlan {
	p := claudeprompt.PlanFor(input, itemPrefix, false)
	return promptPlan{resume: p.Resume, prompt: p.New, full: p.Full}
}

// windowRenderer and WindowPromptLine are copied from claudeagent/window.go:
// a window's prompt is the L2 copy and the public L1 items as text.
func windowRenderer(items []llm.Item) llm.WindowPrompt {
	var scopes llm.ToolScopes
	scopes.Observe(items)
	return func(item llm.Item) (string, bool) {
		if scopes.Nested(item) {
			return "", false
		}
		return WindowPromptLine(item)
	}
}

// WindowPromptLine renders one history item for a window's prompt.
func WindowPromptLine(item llm.Item) (string, bool) {
	switch v := item.Data.(type) {
	case llm.Message:
		switch v.Role {
		case llm.RoleUser:
			return v.Text, true
		case llm.RoleAssistant:
			return "[assistant] " + v.Text, true
		}
	case llm.ToolCall:
		return "[recorded tool call] " + v.Name + " " + v.Arguments, true
	case llm.ToolResult:
		var parts []string
		for _, output := range v.Output {
			if output.Kind == llm.ToolResultText {
				parts = append(parts, output.Value)
			}
		}
		return "[recorded tool result] " + strings.Join(parts, "\n"), true
	}
	return "", false
}

// sessionUUID gives every Unreal Session one stable Copilot conversation,
// distinct from its Claude Code conversation and per Host Session store.
// Copied from claudeagent's sessionUUID with its own key.
func sessionUUID(namespace, session string) string {
	if session == "" {
		return uuid.New().String()
	}
	key := "unreal-agent/copilot/" + session
	if namespace != "" {
		key = "unreal-agent/copilot/" + namespace + "\x00" + session
	}
	sum := sha256.Sum256([]byte(key))
	var id uuid.UUID
	copy(id[:], sum[:16])
	id[6] = id[6]&0x0f | 0x80 // version 8: application-defined
	id[8] = id[8]&0x3f | 0x80 // RFC 9562 variant
	return id.String()
}

func conversationID(base string, opt llm.RequestOptions) string {
	if id := opt.ConversationBindings[ProviderID].ID; id != "" {
		return id
	}
	return base
}

// planWindow is claudeagent's planWindow: each window boundary has its own
// conversation, and a new one gets the whole window while a known one gets
// the items after those it already holds.
func planWindow(ctx context.Context, request llm.Request, opt llm.RequestOptions, base string) (string, promptPlan, error) {
	window := request.Window
	previous := opt.ConversationBindings[ProviderID]
	binding := llm.ConversationBinding{Provider: ProviderID, Boundary: window.Boundary, ID: base}
	if previous.ID != "" && previous.Boundary == window.Boundary {
		binding = previous
	} else if window.Boundary != "" {
		// The same boundary selects the same ID even if a Host stops between
		// committing the window, selecting its conversation and starting it.
		binding.ID = sessionUUID("", base+"\x00"+window.Boundary)
	}
	if binding != previous && opt.RecordConversationBinding != nil {
		if err := opt.RecordConversationBinding(ctx, binding); err != nil {
			return "", promptPlan{}, &Error{Code: "record_conversation_binding", Message: err.Error()}
		}
	}
	render := windowRenderer(request.Input)
	full := render.Render(request.Input)
	delivered := window.DeliveredItems
	if delivered > 0 && delivered <= len(request.Input) && (binding.ID == previous.ID || binding.ID == base) {
		return binding.ID, promptPlan{resume: true, prompt: render.Render(request.Input[delivered:]), full: full}, nil
	}
	return binding.ID, promptPlan{prompt: full, full: full}, nil
}
