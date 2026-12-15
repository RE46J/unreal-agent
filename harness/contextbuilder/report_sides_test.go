package contextbuilder

import (
	"fmt"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// rebuildSides runs one synthetic session through the real builder with the
// provider's reported tokens. It returns the provider's reported input right
// after the first rebuild (R) and right before the next one (T).
func rebuildSides(t *testing.T, p rebuildProvider, role string, config contextengine.Config) (r, tt int64, ok bool) {
	t.Helper()
	f := newContextFixture(t, p.provider, config)
	if role != "" {
		f.b.SetContextPolicy(nil, role)
	}
	f.b.SetWindowSource("fixture", nil)
	f.user(t, "brief", "Continue the review.")
	answer := func(id session.TurnID, text string) {
		t.Helper()
		f.item(t, sessionstore.ItemTurn, session.Turn{ID: id, Type: session.TurnRegular})
		f.item(t, sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: id, Response: llm.Response{
			Usage:  llm.Usage{InputTokens: p.tokens.actual(f.b.turnEstimates[id].tokens)},
			Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: text}}},
		}})
	}
	var records []sessionstore.ContextRecord
	persist := windowRecorder(t, f, &records)
	for i := range 800 {
		answer(session.TurnID(fmt.Sprintf("turn-%04d", i)), strings.Repeat("w", 2_400))
	}
	if err := f.b.PrepareContext(t.Context(), persist, false); err != nil {
		t.Fatal(err)
	}
	boundaries := boundaryRecords(records)
	if len(boundaries) == 0 {
		return 0, 0, false
	}
	r = p.tokens.actual(boundaries[0].Window.AfterTokens)
	for i := range 3_000 {
		answer(session.TurnID(fmt.Sprintf("grow-%04d", i)), strings.Repeat("w", 2_400))
		_, estimate, _, _ := f.b.inputTokens()
		before := len(records)
		if err := f.b.PrepareContext(t.Context(), persist, false); err != nil {
			t.Fatal(err)
		}
		if len(records) > before {
			return r, p.tokens.actual(estimate), true
		}
	}
	return r, 0, false
}

// The child default targets 50,000 reported tokens right after a rebuild and
// 170,000 more before the next one, on every provider. The measurement runs
// the synthetic providers of the RESULT (Claude 26k plus 1.45 times this
// estimate, Sol and DeepSeek 1.15, Luna 1.06) through the real builder. It
// calls no model and no API.
func TestChildRebuildSidesByProvider(t *testing.T) {
	main := contextengine.Config{WindowThresholdTokens: 200_000, PostRebuildRatio: 0.5, L2TargetTokens: 5_000, FallbackWindow: 272_000}
	child, err := (contextengine.Config{FallbackWindow: 272_000}).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"lead", "worker", "collector"} {
		for _, p := range []rebuildProvider{
			{name: "Claude", provider: "claude", tokens: syntheticProvider{fixed: 26_000, ratio: 1.45}},
			{name: "Sol", provider: "openai-codex", tokens: syntheticProvider{ratio: 1.15}},
			{name: "DeepSeek", provider: "opencode-go", tokens: syntheticProvider{ratio: 1.15}},
			{name: "Luna", provider: "openai-codex", tokens: syntheticProvider{ratio: 1.06}},
		} {
			t.Run(role+"/"+p.name, func(t *testing.T) {
				r, tt, ok := rebuildSides(t, p, role, child)
				if !ok {
					t.Fatal("the session never rebuilt twice")
				}
				t.Logf("%-9s %-8s R=%d T=%d", role, p.name, r, tt)
				// R is the target plus at most the header and L2 copy.
				if r < 40_000 || r > 60_000 {
					t.Fatalf("%s %s: rebuild kept %d reported tokens, want about 50000", role, p.name, r)
				}
				// T is R plus W in reported tokens.
				if tt < 170_000+40_000 || tt > 170_000+60_000 {
					t.Fatalf("%s %s: the next rebuild started at %d reported tokens, want about 220000", role, p.name, tt)
				}
			})
		}
	}
	// The main Session keeps the common policy.
	for _, p := range []rebuildProvider{
		{name: "Claude", provider: "claude", tokens: syntheticProvider{fixed: 26_000, ratio: 1.45}},
		{name: "Sol", provider: "openai-codex", tokens: syntheticProvider{ratio: 1.15}},
	} {
		t.Run("main/"+p.name, func(t *testing.T) {
			r, tt, ok := rebuildSides(t, p, "", main)
			if !ok {
				t.Fatal("the session never rebuilt twice")
			}
			t.Logf("%-9s %-8s R=%d T=%d", "main", p.name, r, tt)
			if r < 90_000 || r > 110_000 || tt < 250_000 || tt > 280_000 {
				t.Fatalf("the main policy changed: R=%d T=%d, want about 100000 and 267000", r, tt)
			}
		})
	}
}
