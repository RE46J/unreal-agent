package contextbuilder

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

// rebuildProvider is one synthetic provider: what it reports for this
// builder's estimate, and the reported input the RESULT of 2026-12-07 measured
// for a 10万 rebuild target.
type rebuildProvider struct {
	name, provider string
	tokens         syntheticProvider
	measured       int64
}

// rebuildReported rebuilds one synthetic session through the real builder and
// returns the provider's reported input for the rebuilt window. Claude rebuilds
// at the tool boundary (mid-turn admission, as the RESULT records 17 of 18
// times); the others rebuild at the next turn's threshold.
func rebuildReported(t *testing.T, p rebuildProvider, config contextengine.Config, calibrated bool) int64 {
	t.Helper()
	f := newContextFixture(t, p.provider, config)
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
	for i := range 400 {
		answer(session.TurnID(fmt.Sprintf("turn-%03d", i)), strings.Repeat("w", 2_400))
	}
	var records []sessionstore.ContextRecord
	persist := windowRecorder(t, f, &records)
	if p.provider == "claude" {
		f.user(t, "next", "Keep going through the modules.")
		for round := range 90 {
			id := session.TurnID(fmt.Sprintf("round-%03d", round))
			call := fmt.Sprintf("read-%03d", round)
			f.item(t, sessionstore.ItemTurn, session.Turn{ID: id, Type: session.TurnRegular, ToolContinuation: "next"})
			f.item(t, sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: id, Response: llm.Response{
				Usage: llm.Usage{InputTokens: p.tokens.actual(f.b.turnEstimates[id].tokens)},
				Output: []llm.Item{
					{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: strings.Repeat("a", 200)}},
					{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: call, Name: "Read", Arguments: "{}"}},
				},
			}})
			f.item(t, sessionstore.ItemToolCallStatus, sessionstore.ToolCallStatus{TurnID: id, CallID: call,
				Status: tool.CallStatus{Error: strings.Repeat("r", 2_400)}})
		}
	} else {
		answer("measure", "next")
	}
	// Without the correction this session learns nothing from its own usage.
	if !calibrated {
		f.b.calibration = nil
	}
	var err error
	if p.provider == "claude" {
		// The tool batch pushed the provider's input past the 266,880 budget.
		_, err = f.b.PrepareToolWindow(t.Context(), persist, 266_881, nil)
	} else {
		err = f.b.PrepareContext(t.Context(), persist, false)
	}
	if err != nil {
		t.Fatal(err)
	}
	boundaries := boundaryRecords(records)
	if len(boundaries) != 1 || boundaries[0].Window.RebuildTargetTokens != 100_000 {
		t.Fatalf("%s: expected one rebuild at the 10万 target, got %+v", p.name, boundaries)
	}
	return p.tokens.actual(boundaries[0].Window.AfterTokens)
}

// The RESULT of 2026-12-07 measured, right after a rebuild, the reported input
// against the estimated one: Claude 1.90 (about 26k fixed plus 1.45 times the
// estimate), Sol 1.15, DeepSeek 1.15, Luna 1.06, and a median reported input of
// 11.3万 (Claude, Sol), 11.4万 (DeepSeek), 10.1万 (Luna) for a 10万 target. This
// runs each synthetic session through the real builder with and without the
// correction. It calls no model and no API.
func TestRebuildCalibrationReportedInputByProvider(t *testing.T) {
	config := contextengine.Config{
		WindowThresholdTokens: 200_000, PostRebuildRatio: 0.5, L2TargetTokens: 5_000, FallbackWindow: 272_000,
	}
	for _, p := range []rebuildProvider{
		{name: "Claude", provider: "claude", tokens: syntheticProvider{fixed: 26_000, ratio: 1.45}, measured: 113_000},
		{name: "Sol", provider: "openai-codex", tokens: syntheticProvider{ratio: 1.15}, measured: 113_000},
		{name: "DeepSeek", provider: "opencode-go", tokens: syntheticProvider{ratio: 1.15}, measured: 114_000},
		{name: "Luna", provider: "openai-codex", tokens: syntheticProvider{ratio: 1.06}, measured: 101_000},
	} {
		t.Run(p.name, func(t *testing.T) {
			before, after := rebuildReported(t, p, config, false), rebuildReported(t, p, config, true)
			t.Logf("%-8s target=100000 reported without=%d with=%d (the RESULT measured %d)", p.name, before, after, p.measured)
			// Without the correction the window reproduces the measured overshoot.
			if math.Abs(float64(before-p.measured)) > 10_000 {
				t.Fatalf("%s without correction reports %d, the RESULT measured %d", p.name, before, p.measured)
			}
			// With it the reported input lands within 5% of the target.
			if math.Abs(float64(after-100_000)) > 5_000 {
				t.Fatalf("%s with correction reports %d, want ~100000", p.name, after)
			}
		})
	}
}
