package analysis

import (
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// keepAliveActivity is the usage one cache keep-alive records: the turn ID
// with the keep-alive stamp, the keep-alive's reason and no turn behind it.
func keepAliveActivity(at time.Time, id, model string, input, read int64) llm.ActivityRecord {
	return llm.ActivityRecord{Kind: "claude_usage", ID: id, Provider: "claude", Model: model, Reason: "cache_keepalive", EndedAt: at,
		Usage: &llm.Usage{InputTokens: input, CachedInputTokens: read, OutputTokens: 3}}
}

func TestKeepAliveUsageHasItsOwnAnalyzeLine(t *testing.T) {
	a := New("keepalive")
	at := time.Date(2026, 12, 8, 16, 0, 0, 0, time.UTC)
	activity := keepAliveActivity(at, "turn-9:keepalive:1796747690", "claude-opus-5-5", 120_000, 118_000)
	a.Apply(host.HistoryItem{RecordedAt: at, Data: sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity, Activity: &activity}})
	split := llm.ActivityRecord{Kind: "provider_usage", ID: "turn-9:keepalive:1796747690", Provider: "claude", Model: "claude-opus-5-5", Reason: "cache_keepalive", EndedAt: at,
		Usage: &llm.Usage{InputTokens: 120_000, CachedInputTokens: 118_000, OutputTokens: 3}}
	a.Apply(host.HistoryItem{RecordedAt: at, Data: sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity, Activity: &split}})
	r := a.Snapshot(at, false, false, nil, nil)
	text := strings.Join(Lines(r, "usage", true), "\n")
	if !strings.Contains(text, "Claude Code cache keep-alive usage turn-9:keepalive:1796747690") ||
		!strings.Contains(text, "reason=cache_keepalive") || strings.Contains(text, "(turn total)") {
		t.Fatalf("/analyze did not keep the keep-alive apart from a turn:\n%s", text)
	}
}

// A child's keep-alive usage enters the child's own usage samples, so the
// usage panel and the tree count the cost of keeping its parent's cache warm.
func TestChildKeepAliveUsageJoinsTheChildsUsage(t *testing.T) {
	at := time.Date(2026, 12, 8, 16, 0, 0, 0, time.UTC)
	child := New("child")
	child.projected, child.childOnly = true, true
	for i, activity := range []llm.ActivityRecord{
		{Kind: "claude_usage", ID: "turn-1", Provider: "claude", Model: "claude-opus-5-5", EndedAt: at, Usage: &llm.Usage{InputTokens: 1_000, OutputTokens: 10}},
		keepAliveActivity(at.Add(time.Minute), "turn-1:keepalive:1796747690", "claude-opus-5-5", 2_000, 1_900),
	} {
		child.Apply(host.HistoryItem{Sequence: sessionstore.Sequence(i + 1), RecordedAt: at, Data: sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity, Activity: &activity}})
	}
	samples := child.usageSamples("worker")
	if len(samples) != 2 {
		t.Fatalf("child usage samples = %d, want the turn and the keep-alive", len(samples))
	}
	var total viewer.Usage
	for _, sample := range samples {
		total.Input += sample.Usage.Input
		total.CachedInput += sample.Usage.CachedInput
		total.Output += sample.Usage.Output
	}
	if total.Input != 3_000 || total.CachedInput != 1_900 || total.Output != 13 {
		t.Fatalf("child usage = %+v, want the keep-alive's tokens included", total)
	}
}
