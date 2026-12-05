package host

import (
	"context"
	"maps"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func (s *Session) recordConversationBinding(ctx context.Context, binding llm.ConversationBinding) error {
	return (&serializedStore{Session: s}).AppendHostRecord(ctx, s.ID, sessionstore.HostRecord{
		Version: 1, Kind: sessionstore.HostContext,
		Context: &sessionstore.ContextRecord{Kind: sessionstore.ContextConversationBinding, Provider: binding.Provider, ConversationBinding: &binding},
	})
}

// The provider-specific measurements and bindings are current values, not
// historical response bodies. Before the first recorded provider, legacy
// response usage belongs to the Session's current selection.
type conversationProjection struct {
	provider      string
	fallback      int64
	fallbackKnown bool
	tokens        map[string]int64
	explicit      map[string]bool
	bindings      map[string]llm.ConversationBinding
}

func (c *conversationProjection) observe(item sessionstore.Item) {
	if item.Kind == sessionstore.ItemFork {
		clear(c.bindings)
	}
	switch d := item.Data.(type) {
	case sessionstore.HostRecord:
		switch d.Kind {
		case "configuration":
			if selection := sessionstore.SelectionFromConfiguration(d.Configuration); selection != nil {
				c.provider = selection.Provider
			}
		case sessionstore.HostRuntimeApplied:
			if d.Selection != nil {
				c.provider = d.Selection.Provider
			}
		case sessionstore.HostContext:
			if d.Context == nil {
				return
			}
			if d.Context.Kind == sessionstore.ContextConversationBinding && d.Context.ConversationBinding != nil {
				binding := *d.Context.ConversationBinding
				if c.bindings == nil {
					c.bindings = make(map[string]llm.ConversationBinding)
				}
				c.bindings[binding.Provider] = binding
			}
			if r := d.Context.Conversation; r != nil {
				if c.explicit == nil {
					c.explicit = make(map[string]bool)
				}
				c.explicit[r.Provider] = true
				delete(c.tokens, r.Provider)
				if r.InputKnown {
					c.setTokens(r.Provider, r.InputTokens)
				}
			}
		}
	case sessionstore.ModelResponse:
		if c.provider == "" || !c.explicit[c.provider] {
			if usage := llm.ReportedTokens(d.Response.Usage); usage.InputKnown {
				if c.provider == "" {
					c.fallback, c.fallbackKnown = usage.Input, true
				} else {
					c.setTokens(c.provider, usage.Input)
				}
			}
		}
	}
}

func (c *conversationProjection) setTokens(provider string, tokens int64) {
	if c.tokens == nil {
		c.tokens = make(map[string]int64)
	}
	c.tokens[provider] = tokens
}

func (s *Session) conversationStateLocked() (map[string]int64, map[string]llm.ConversationBinding) {
	c := &s.conversation
	tokens := make(map[string]int64, len(c.tokens))
	maps.Copy(tokens, c.tokens)
	if c.fallbackKnown && s.selection != nil && s.selection.Provider != "" && !c.explicit[s.selection.Provider] {
		if _, measured := tokens[s.selection.Provider]; !measured {
			tokens[s.selection.Provider] = c.fallback
		}
	}
	bindings := make(map[string]llm.ConversationBinding, len(c.bindings))
	maps.Copy(bindings, c.bindings)
	return tokens, bindings
}
