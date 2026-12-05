package analysis

import (
	"slices"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

func TestSubscriptionWindowsClaudeWeeklyModels(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	reset := now.Add(48 * time.Hour)
	observations := llm.SubscriptionObservations{
		{Provider: "claude", SubscriptionUsage: llm.SubscriptionUsage{Window: "seven_day_zetta", UsedPercent: new(31.0), ResetsAt: reset}},
		{Provider: "opencode-go", SubscriptionUsage: llm.SubscriptionUsage{Window: "monthly"}},
		{Provider: "claude", SubscriptionUsage: llm.SubscriptionUsage{Window: "seven_day_fable", UsedPercent: new(18.0), ResetsAt: reset}},
		{Provider: "claude", SubscriptionUsage: llm.SubscriptionUsage{Window: "seven_day_"}},
		{Provider: "openai-codex", SubscriptionUsage: llm.SubscriptionUsage{Window: "seven_day_fable"}},
	}
	var got []string
	for _, w := range SubscriptionWindows(observations, now) {
		got = append(got, w.Provider+"/"+w.Window+":"+w.State)
		if w.Provider == "claude" && w.Window == "seven_day_fable" &&
			(w.UsedPercent == nil || *w.UsedPercent != 18 || !w.ResetsAt.Equal(reset) || w.Status != "") {
			t.Fatalf("Fable observation not preserved: %+v", w)
		}
	}
	want := []string{
		"openai-codex/primary:unknown", "openai-codex/secondary:unknown",
		"claude/five_hour:unknown", "claude/seven_day:unknown",
		"claude/seven_day_fable:observed", "claude/seven_day_opus:unknown", "claude/seven_day_sonnet:unknown", "claude/seven_day_zetta:observed",
		"claude/overage:unknown", "opencode-go/monthly:unknown", "claude/seven_day_:unknown", "openai-codex/seven_day_fable:unknown",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("subscription windows:\ngot  %v\nwant %v", got, want)
	}
}
