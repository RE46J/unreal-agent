package contextbuilder

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// W is the growth of the provider's reported input between rebuilds. A
// session that has measured its provider compares the estimated growth
// converted to reported tokens, so every provider rebuilds after the same
// reported growth.
func TestReportedGrowthUsesTheLearnedRatio(t *testing.T) {
	const growth = 100_000
	for _, test := range []struct {
		name   string
		growth int64
		want   int64
	}{
		{name: "unmeasured", growth: growth, want: 100_000},
		{name: "claude", growth: growth, want: 145_000},
		{name: "sol", growth: growth, want: 115_000},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := &builder{provider: "claude", request: llm.Request{Model: llm.Model{ID: "synthetic-model"}}}
			switch test.name {
			case "claude":
				// 26,000 fixed plus 1.45 times the estimate: the fixed part
				// cancels in a difference, so only the ratio applies.
				b.observeCalibration("claude", "synthetic-model", 20_000, 55_000)
				b.observeCalibration("claude", "synthetic-model", 120_000, 200_000)
			case "sol":
				b.observeCalibration("claude", "synthetic-model", 100_000, 115_000)
			}
			if got := b.reportedGrowthTokens(test.growth); got != test.want {
				t.Fatalf("growth %d reported as %d, want %d", test.growth, got, test.want)
			}
		})
	}
	// The bounded ratio keeps W reachable: a provider that reports less than
	// this estimate cannot shrink the growth below one.
	b := &builder{provider: "claude"}
	b.observeCalibration("claude", "", 10_000, 6_000)
	if got := b.reportedGrowthTokens(10_000); got != 10_000 {
		t.Fatalf("a ratio below one grew the window by %d", got)
	}
	if got := b.reportedGrowthTokens(-5); got != -5 {
		t.Fatalf("negative growth became %d", got)
	}
}

// windowGrowth rebuilds one claude session, then adds history one turn at a
// time until the next rebuild. It returns the estimated growth and the growth
// the provider reported for the same requests. A session that reports no usage
// has not measured its provider: the threshold keeps comparing estimates.
func windowGrowth(t *testing.T, reportUsage bool, threshold int64) (estimateGrowth, reportedGrowth int64, ok bool) {
	t.Helper()
	provider := syntheticProvider{fixed: 26_000, ratio: 1.45}
	config := contextengine.Config{WindowThresholdTokens: threshold, PostRebuildRatio: 0.2, L2TargetTokens: 2_000, FallbackWindow: 272_000}
	f := newContextFixture(t, "claude", config)
	// A non-empty state copy makes every later rebuild compare growth inside
	// its window instead of the whole input, as a real Session does.
	state := contextstate.State{Requests: contextstate.Entries[contextstate.Request]{Current: map[string]contextstate.Request{
		"active": {ID: "active", Text: "Continue the review.", Origin: contextstate.HumanInput, Status: contextstate.RequestActive},
	}}}
	f.b.SetWindowSource("fixture", func(context.Context) (contextstate.State, sessionstore.Sequence, error) {
		return state, f.sequence, nil
	})
	f.user(t, "brief", "Continue the review.")
	answer := func(id session.TurnID, text string) {
		t.Helper()
		f.item(t, sessionstore.ItemTurn, session.Turn{ID: id, Type: session.TurnRegular})
		// The turn's estimate registers with its Turn, so read it afterwards.
		response := llm.Response{Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: text}}}}
		if reportUsage {
			response.Usage = llm.Usage{InputTokens: provider.actual(f.b.turnEstimates[id].tokens)}
		}
		f.item(t, sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: id, Response: response})
	}
	for i := range 200 {
		answer(session.TurnID(fmt.Sprintf("turn-%03d", i)), strings.Repeat("w", 2_400))
	}
	var records []sessionstore.ContextRecord
	persist := windowRecorder(t, f, &records)
	if err := f.b.PrepareContext(t.Context(), persist, false); err != nil {
		t.Fatal(err)
	}
	if got := boundaryRecords(records); len(got) != 1 {
		t.Fatalf("expected one rebuild, got %d of %d records", len(got), len(records))
	}
	if len(f.b.calibration) != map[bool]int{true: 1, false: 0}[reportUsage] {
		t.Fatalf("calibration entries = %d, reportUsage = %t", len(f.b.calibration), reportUsage)
	}
	after := records[0].Window.AfterTokens
	for i := range 2_000 {
		answer(session.TurnID(fmt.Sprintf("grow-%03d", i)), strings.Repeat("w", 2_400))
		_, estimate, _, _ := f.b.inputTokens()
		before := len(records)
		if err := f.b.PrepareContext(t.Context(), persist, false); err != nil {
			t.Fatal(err)
		}
		if len(records) > before {
			boundaries := boundaryRecords(records)
			w := boundaries[len(boundaries)-1].Window
			if w.ThresholdTokens != threshold || !slices.Contains(w.Causes, "threshold") {
				t.Fatalf("boundary used W %d with causes %v, want the threshold", w.ThresholdTokens, w.Causes)
			}
			estimateGrowth = estimate - after
			reportedGrowth = provider.actual(estimate) - provider.actual(after)
			// A measured session compares the converted estimate, so its
			// reported growth is what reached W.
			if reportUsage {
				if got := f.b.reportedGrowthTokens(estimateGrowth); math.Abs(float64(got-reportedGrowth)) > 1 {
					t.Fatalf("reported growth %d does not match the conversion %d", reportedGrowth, got)
				}
			}
			return estimateGrowth, reportedGrowth, true
		}
	}
	return 0, 0, false
}

// The next rebuild starts after W of the provider's reported growth, not after
// W of estimated growth. Claude reports 1.45 times this estimate, so the
// estimate grows by about W/1.45 while the provider reports about W. Before the
// session measures its provider the threshold keeps comparing estimates.
func TestWindowRebuildsAfterWInReportedTokens(t *testing.T) {
	const threshold, ratio = 40_000, 1.45
	unmeasuredEstimate, unmeasuredReported, ok := windowGrowth(t, false, threshold)
	if !ok {
		t.Fatal("the unmeasured session never rebuilt")
	}
	if unmeasuredEstimate < threshold || unmeasuredEstimate > threshold+2_000 {
		t.Fatalf("unmeasured growth %d did not match W %d", unmeasuredEstimate, threshold)
	}
	measuredEstimate, measuredReported, ok := windowGrowth(t, true, threshold)
	if !ok {
		t.Fatal("the measured session never rebuilt")
	}
	wantEstimate := float64(threshold) / ratio
	if math.Abs(float64(measuredEstimate)-wantEstimate) > 2_000 {
		t.Fatalf("estimated growth %d at the rebuild, want about %.0f so the provider reports W", measuredEstimate, wantEstimate)
	}
	if math.Abs(float64(measuredReported)-threshold) > 2_000 {
		t.Fatalf("reported growth %d at the rebuild, want about %d", measuredReported, threshold)
	}
	// Without the measurement the same session rebuilt once the estimate alone
	// reached W, which Claude reports as 1.45 times W.
	if want := float64(threshold) * ratio; math.Abs(float64(unmeasuredReported)-want) > 3_000 {
		t.Fatalf("unmeasured session reported %d before its rebuild, want about %.0f", unmeasuredReported, want)
	}
	if unmeasuredReported <= measuredReported+threshold/4 {
		t.Fatalf("measuring the provider did not shorten the reported growth before a rebuild: %d then %d",
			unmeasuredReported, measuredReported)
	}
}

// Admission keeps comparing the provider's own reported input and the
// uncorrected estimate with the configured budget. Converting growth to
// reported tokens must not change that decision.
func TestReportedGrowthDoesNotChangeAdmission(t *testing.T) {
	const budget = 60_000
	provider := syntheticProvider{fixed: 26_000, ratio: 1.45}
	run := func(learn bool) (measured bool, causes []string, input int64) {
		t.Helper()
		config := contextengine.Config{
			WindowThresholdTokens: 400_000, PostRebuildRatio: 0.2, L2TargetTokens: 2_000, FallbackWindow: 272_000, InputBudget: budget,
		}
		f := newContextFixture(t, "claude", config)
		f.b.SetWindowSource("fixture", nil)
		state := contextstate.State{Requests: contextstate.Entries[contextstate.Request]{Current: map[string]contextstate.Request{
			"active": {ID: "active", Text: "Continue the review.", Origin: contextstate.HumanInput, Status: contextstate.RequestActive},
		}}}
		f.b.SetWindowSource("fixture", func(context.Context) (contextstate.State, sessionstore.Sequence, error) {
			return state, f.sequence, nil
		})
		f.user(t, "brief", "Continue the review.")
		for i := range 200 {
			id := session.TurnID(fmt.Sprintf("turn-%03d", i))
			f.item(t, sessionstore.ItemTurn, session.Turn{ID: id, Type: session.TurnRegular})
			response := llm.Response{Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: strings.Repeat("w", 2_400)}}}}
			if learn {
				response.Usage = llm.Usage{InputTokens: provider.actual(f.b.turnEstimates[id].tokens)}
			}
			f.item(t, sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: id, Response: response})
		}
		var records []sessionstore.ContextRecord
		if err := f.b.PrepareContext(t.Context(), windowRecorder(t, f, &records), false); err != nil {
			t.Fatal(err)
		}
		boundaries := boundaryRecords(records)
		if len(boundaries) != 1 {
			t.Fatalf("learn=%t: expected one rebuild, got %d", learn, len(boundaries))
		}
		w := boundaries[0].Window
		if w.BeforeTokens <= budget {
			t.Fatalf("learn=%t: the fixture did not exceed the input budget: %+v", learn, w)
		}
		return w.BeforeMeasurement != "estimated", w.Causes, w.BeforeTokens
	}
	learnedMeasured, learnedCauses, learnedInput := run(true)
	unlearnedMeasured, unlearnedCauses, unlearnedInput := run(false)
	if !learnedMeasured || unlearnedMeasured {
		t.Fatalf("measurement flags = %t %t, want only the learned session measured", learnedMeasured, unlearnedMeasured)
	}
	// Both rebuild for admission alone: the growth converted to reported
	// tokens stays below W in each, so the conversion does not add a cause.
	// The input itself differs only because a measured prefix reports more,
	// which admission already did before the conversion existed.
	if !slices.Equal(learnedCauses, unlearnedCauses) || !slices.Equal(learnedCauses, []string{"admission"}) ||
		learnedInput <= budget || unlearnedInput <= budget {
		t.Fatalf("learning the ratio changed admission: %v %d vs %v %d",
			learnedCauses, learnedInput, unlearnedCauses, unlearnedInput)
	}
}
