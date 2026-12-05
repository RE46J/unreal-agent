package llm

import (
	"testing"
	"time"
)

func TestClaudeUsagePercentSurvivesStatusMerge(t *testing.T) {
	at := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	reset := at.Add(10 * time.Minute)
	observe := func(latest *SubscriptionObservations, u SubscriptionUsage, at time.Time) {
		u.Window = "five_hour"
		latest.Observe(ActivityRecord{Kind: ActivitySubscriptionUsage, Provider: "claude", Subscription: []SubscriptionUsage{u}}, at)
	}
	for _, tc := range []struct {
		name, status           string
		probeReset, eventReset time.Time
		at                     time.Time
		want                   bool
	}{
		{"matching displayed minute", "allowed", reset, reset.Add(43 * time.Second), reset.Add(time.Second), true},
		{"warning with no reset", "allowed_warning", reset, time.Time{}, at.Add(time.Minute), true},
		{"rejection with no utilization", "rejected", reset, reset.Add(43 * time.Second), at.Add(time.Minute), true},
		{"probe reset unreadable", "allowed", time.Time{}, reset, at.Add(time.Minute), true},
		{"both resets unknown", "allowed", time.Time{}, time.Time{}, at.Add(time.Minute), true},
		{"elapsed period without a reset", "allowed", time.Time{}, time.Time{}, at.Add(5 * time.Hour), false},
		{"expired even at exact second", "allowed", reset, reset.Add(43 * time.Second), reset.Add(43 * time.Second), false},
		{"new cycle", "allowed", reset, reset.Add(5 * time.Hour), reset, false},
		{"new cycle after unreadable reset", "allowed", time.Time{}, reset.Add(5 * time.Hour), reset, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probe, events SubscriptionObservations
			observe(&probe, SubscriptionUsage{UsedPercent: new(18.0), ResetsAt: tc.probeReset, PercentFromClaudeUsage: true}, at)
			observe(&events, SubscriptionUsage{Status: tc.status, ResetsAt: tc.eventReset}, tc.at)
			before, after := probe.Clone(), events.Clone()
			before.Merge(events)
			after.Merge(probe)
			for _, latest := range []SubscriptionObservations{before, after} {
				got := latest[0]
				if got.Status != tc.status || got.ObservedAt != tc.at {
					t.Fatalf("latest status not kept: %+v", got)
				}
				if !tc.want {
					if got.UsedPercent != nil {
						t.Fatalf("old percentage carried into a new cycle: %+v", got)
					}
					continue
				}
				wantReset := tc.eventReset
				if wantReset.IsZero() {
					wantReset = tc.probeReset
				}
				if got.UsedPercent == nil || *got.UsedPercent != 18 || got.PercentTime() != at ||
					!got.PercentFromClaudeUsage || got.ResetsAt != wantReset {
					t.Fatalf("independent usage measurement lost: %+v", got)
				}
			}
		})
	}
}
