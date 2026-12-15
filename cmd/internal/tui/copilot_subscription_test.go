package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// copilotMonth observes the Copilot CLI route's month window as the turn
// records it: one monthly window per turn, whatever the seat could be read as.
func copilotMonth(s *Snapshot, at time.Time, window llm.SubscriptionUsage) {
	s.SubscriptionUsage.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "github-copilot",
		Subscription: []llm.SubscriptionUsage{window}}, at)
}

// copilotMonthWindow finds the Copilot month among the footer's windows.
func copilotMonthWindow(t *testing.T, windows []analysis.SubscriptionWindow) analysis.SubscriptionWindow {
	t.Helper()
	for _, w := range windows {
		if w.Provider == "github-copilot" && w.Window == "monthly" {
			return w
		}
	}
	t.Fatalf("the footer has no Copilot month: %+v", windows)
	return analysis.SubscriptionWindow{}
}

// The Copilot CLI route's month is the premium_interactions allowance: what is
// left, an unlimited seat, an allowance that may be exceeded once it is used
// up, and a month the turn could not read (U21, U32).
func TestCopilotFooterShowsTheMonthlyAllowance(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	reset := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		window llm.SubscriptionUsage
		state  string
		left   float64
		ja     string
		ascii  string
	}{
		{
			name:   "37 percent left, with the reset date",
			window: llm.SubscriptionUsage{Window: "monthly", UsedPercent: new(63.0), ResetsAt: reset},
			state:  "observed", left: 37,
			ja: "Copilot 月 残り37%", ascii: "Copilot month left 37%",
		},
		{
			name:   "an unlimited seat",
			window: llm.SubscriptionUsage{Window: "monthly", Status: llm.SubscriptionUnlimited, ResetsAt: reset},
			state:  "unknown",
			ja:     "Copilot 月 無制限", ascii: "Copilot month unlimited",
		},
		{
			name:   "used up, and the seat may go past the allowance",
			window: llm.SubscriptionUsage{Window: "monthly", UsedPercent: new(100.0), Status: llm.SubscriptionOverageAllowed, ResetsAt: reset},
			state:  "observed", left: 0,
			ja: "Copilot 月 残り0% 超過可", ascii: "Copilot month left 0% overage ok",
		},
		{
			name:   "an unreadable month",
			window: llm.SubscriptionUsage{Window: "monthly", Status: llm.SubscriptionUnknown},
			state:  "unknown",
			ja:     "Copilot 月 不明", ascii: "Copilot month unknown",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s Snapshot
			copilotMonth(&s, now, tc.window)
			for _, theme := range []struct {
				name  string
				theme Theme
				want  string
			}{
				{"UTF-8", Theme{Plain: true}, tc.ja},
				{"ASCII", Theme{Plain: true, ASCII: true}, tc.ascii},
			} {
				u := UIState{Now: now, Theme: theme.theme}
				windows := subscriptionWindows(s, u)
				window := copilotMonthWindow(t, windows)
				if window.State != tc.state || !window.ResetsAt.Equal(tc.window.ResetsAt) ||
					(window.UsedPercent == nil) != (tc.window.UsedPercent == nil) ||
					window.UsedPercent != nil && remainingPercent(*window.UsedPercent) != tc.left {
					t.Fatalf("%s window = %+v", theme.name, window)
				}
				if got := subscriptionBar(windows, theme.theme, 160).plain(); !strings.Contains(got, theme.want) {
					t.Fatalf("%s footer lacks %q: %q", theme.name, theme.want, got)
				}
			}
		})
	}
}

// The month is the premium_interactions allowance alone: the chat and
// completion allowances Copilot also reports never reach the footer, and the
// reset date stays in the analysis view as it does for every other window.
func TestCopilotFooterShowsOnlyThePremiumAllowance(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	reset := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	var s Snapshot
	s.SubscriptionUsage.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "github-copilot",
		Subscription: []llm.SubscriptionUsage{
			{Window: "chat", Status: llm.SubscriptionUnlimited, ResetsAt: reset},
			{Window: "completions", UsedPercent: new(20.0), ResetsAt: reset},
			{Window: "monthly", UsedPercent: new(63.0), ResetsAt: reset},
		}}, now)
	u := UIState{Now: now, Theme: Theme{Plain: true}}
	windows := subscriptionWindows(s, u)
	var copilot []string
	for _, w := range windows {
		if w.Provider == "github-copilot" {
			copilot = append(copilot, w.Window)
		}
	}
	if len(copilot) != 1 || copilot[0] != "monthly" {
		t.Fatalf("the Copilot windows = %v, want the month alone", copilot)
	}
	bar := subscriptionBar(windows, u.Theme, 160).plain()
	if !strings.Contains(bar, "Copilot 月 残り37%") || strings.Contains(bar, "chat") || strings.Contains(bar, "completions") ||
		strings.Contains(bar, "2027-01-01") {
		t.Fatalf("footer = %q", bar)
	}
}

// An unreadable month is recorded as unknown rather than dropped, so the
// footer says so once the Session has used the route; a Session that never did
// shows no Copilot window at all.
func TestCopilotFooterSaysUnknownWhenQuotaIsUnreadable(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	var untouched Snapshot
	untouched.SubscriptionUsage.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude",
		Subscription: []llm.SubscriptionUsage{{Window: "five_hour", UsedPercent: new(10.0)}}}, now)
	for _, w := range subscriptionWindows(untouched, UIState{Now: now}) {
		if w.Provider == "github-copilot" {
			t.Fatalf("a Session that never used the route shows its month: %+v", w)
		}
	}
	var s Snapshot
	copilotMonth(&s, now, llm.SubscriptionUsage{Window: "monthly", Status: llm.SubscriptionUnknown})
	bar := subscriptionBar(subscriptionWindows(s, UIState{Now: now, Theme: Theme{Plain: true}}), Theme{Plain: true}, 160).plain()
	if !strings.Contains(bar, "Copilot 月 不明") {
		t.Fatalf("footer = %q", bar)
	}
}

// A turn that reported no usage records no month at all, so the footer keeps
// the last reading: 37% left stays in the bar after such a turn, rather than
// turning into 不明 (U21, U32).
func TestCopilotFooterKeepsTheLastMonthAfterAFailedTurn(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	reset := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	var s Snapshot
	copilotMonth(&s, now, llm.SubscriptionUsage{Window: "monthly", UsedPercent: new(63.0), ResetsAt: reset})
	// The next turn ended before a model call reported usage, so it recorded
	// no subscription activity; nothing else arrives to replace the reading.
	later := now.Add(time.Minute)
	s.SubscriptionUsage.Observe(llm.ActivityRecord{Kind: llm.ActivityModelFailure, Provider: "github-copilot", Reason: "rate_limit: Too many requests"}, later)
	u := UIState{Now: later, Theme: Theme{Plain: true}}
	windows := subscriptionWindows(s, u)
	window := copilotMonthWindow(t, windows)
	if window.State != "observed" || window.UsedPercent == nil || remainingPercent(*window.UsedPercent) != 37 || !window.ResetsAt.Equal(reset) {
		t.Fatalf("the failed turn changed the month: %+v", window)
	}
	bar := subscriptionBar(windows, u.Theme, 160).plain()
	if !strings.Contains(bar, "Copilot 月 残り37%") || strings.Contains(bar, "不明") {
		t.Fatalf("footer = %q", bar)
	}
}
