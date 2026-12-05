package analysis

import (
	"encoding/json/v2"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/internal/testsession"
)

func TestRecordedLayerOverridesWorkerTemplate(t *testing.T) {
	for _, source := range []string{"plan", "configuration", "activity", "legacy"} {
		t.Run(source, func(t *testing.T) {
			main, child := New("main"), New("child")
			node := &TreeNode{acc: child, parent: "main", handle: "start", template: "worker-max", observed: true}
			switch source {
			case "plan":
				node.layer = "lead"
			case "configuration":
				child.Apply(host.HistoryItem{Data: sessionstore.HostRecord{Kind: "configuration", Configuration: []byte(`{"ParentID":"main","Template":"worker-max","Layer":"lead"}`)}})
			case "activity":
				main.metrics.starts["start"] = childStart{layer: "lead"}
			}
			r := (&Tree{nodes: []*TreeNode{{acc: main, observed: true}, node}}).Snapshot(nil)
			wantLayer, wantSource := "lead", "measured"
			if source == "legacy" {
				wantLayer, wantSource = "worker", "derived"
			}
			if s := r.Sessions[1]; s.Layer != wantLayer || s.LayerSource != wantSource {
				t.Fatalf("layer=%q (%s); want %q (%s)", s.Layer, s.LayerSource, wantLayer, wantSource)
			}
			lines := strings.Join(treeLines(r), "\n")
			if !strings.Contains(lines, "child ["+wantLayer+"; layer "+wantSource+";") {
				t.Fatal("/analyze does not show the resolved layer", lines)
			}
			// A child opened as the analysis root uses its own recorded layer.
			if source == "configuration" {
				standalone := (&Tree{nodes: []*TreeNode{{acc: child, observed: true}}}).Snapshot(nil)
				if standalone.Sessions[0].Layer != "lead" || standalone.Sessions[0].LayerSource != "measured" {
					t.Fatal("child-only analysis lost its layer", standalone.Sessions[0])
				}
			}
		})
	}
}

func TestTreeReaderUsesLayerFromStartPlan(t *testing.T) {
	dir := t.TempDir()
	store, err := localfile.New(dir)
	checkTreeReaderFixture(t, err)
	root, err := store.Create(t.Context(), "main")
	checkTreeReaderFixture(t, err)
	cfg := treeReaderConfig(t, dir, "main", "start")
	cfg.Layer, cfg.Template = "lead", "collector"
	treeReaderStart(t, store, cfg)
	// Prove the edge without a layer in the child's own configuration or
	// child_start telemetry. Only the recorded plan can supply "lead".
	cfg.Layer = ""
	treeReaderCreateChild(t, store, cfg.ChildID, cfg)
	report, err := NewTreeReader(dir).Read(t.Context(), "main", root.Session.CreatedAt.Add(time.Hour), nil, nil)
	checkTreeReaderFixture(t, err)
	r := report.Report.Tree
	if r.Partial || len(r.Sessions) != 2 || r.Sessions[1].Layer != "lead" || r.Sessions[1].LayerSource != "measured" || len(r.Workers) != 0 {
		t.Fatal("plan's resolved layer lost without activity telemetry", r)
	}
}

func TestWorkerTierTreeReworkArchiveAndExports(t *testing.T) {
	dir := t.TempDir()
	fixture := testsession.WriteWorkerTierTree(t, dir)
	reader := NewTreeReader(dir)
	now := fixture.At.Add(time.Hour)
	before, err := reader.Read(t.Context(), "main", now, nil, nil)
	checkTreeReaderFixture(t, err)
	r := before.Report.Tree
	if r.Partial || len(r.Sessions) != 8 || len(r.Layers) != 4 || len(r.Workers) != 2 || len(r.Tasks) != 5 {
		t.Fatalf("incomplete tree: %+v", r)
	}
	var flash, qwen WorkerSummary
	for _, w := range r.Workers {
		if w.Model == "deepseek-v4.1-flash" {
			flash = w
		} else if w.Model == "qwen3.8-flash" {
			qwen = w
		}
	}
	if flash.Rework.Normal != 2 || flash.Rework.Reviewed != 2 || flash.Rework.Rejected != 1 || flash.Rework.Reworked != 1 || flash.Rework.Redelegated != 1 || flash.Rework.Failed != 1 || flash.Rework.RejectRate.Value != .5 || flash.Rework.ReworkRate.Value != .5 {
		t.Fatalf("wrong flash denominator/counts: %+v", flash)
	}
	if qwen.Rework.Normal != 2 || qwen.Rework.Reviewed != 1 || qwen.Rework.Unreviewed != 1 || qwen.Rework.Canceled != 1 || qwen.Rework.ReworkRate.Value != 0 || qwen.TotalTokens.Unknown != 1 {
		t.Fatalf("counted unreviewed/canceled as reviewed normal: %+v", qwen)
	}
	if flash.Tasks != 2 || flash.Attempts != 3 || flash.WallTime.Value != 50 || flash.TimePerTask.Value != 25 || flash.Elapsed.Value != 60 || flash.ElapsedPerTask.Value != 30 || flash.TotalTokens.Value != 3400 || flash.TokensPerTask.Value != 1700 {
		t.Fatalf("lost retry cost: %+v", flash)
	}
	for _, g := range r.Layers {
		if g.Layer == "worker" && g.Model == "deepseek-v4.1-flash" {
			if g.Requests != 3 || g.Usage.Input != 2100 || g.Usage.Output != 1300 || g.Usage.CachedInput != 400 || g.OutputTPS.Value != 260 || g.OutputTPS.Measured != 3 || g.UsageLimitWait.Value != 2 || g.ChildWallTime.Value != 50 || g.FirstResponse.Value != 11 || !g.ListPriceUSD.Known {
				t.Fatalf("wrong measured metrics: %+v", g)
			}
		}
		if g.Layer == "worker" && g.Model == "qwen3.8-flash" {
			if g.OutputTPS.Value != 100 || g.OutputTPS.Derived != 1 || g.OutputTPS.Unknown != 1 || g.RequestDuration.Value != 5 || g.RequestDuration.Unknown != 1 || g.RecordedLayers != 2 || g.DerivedLayers != 1 {
				t.Fatalf("missing timing treated as zero/all tokens divided by known time: %+v", g)
			}
		}
		if g.Layer == "lead" && (g.Model != "gpt-6.2-sol" || g.ListPriceUSD.Known || g.ListPriceUSD.Unknown != 1) {
			t.Fatalf("invented price for unknown model: %+v", g)
		}
	}
	for _, s := range r.Sessions {
		if s.ID == fixture.Workers["qwen-no-timing"] && (s.LayerSource != "derived" || s.Requests[0].Duration.Known || s.Requests[0].OutputTPS.Known) {
			t.Fatal("legacy layer/timing not labelled", s)
		}
	}
	store, err := localfile.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []localfile.ArchiveEntry{{ChildID: fixture.Workers["qwen-archived"], ParentID: fixture.Lead, OperationID: "qwen-archived", Status: operation.StatusCompleted}, {ChildID: fixture.Lead, ParentID: "main", OperationID: "lead-start", Status: operation.StatusCompleted}} {
		if moved, err := store.ArchiveChild(t.Context(), a); err != nil || !moved {
			t.Fatal("archive failed", moved, err)
		}
	}
	after, err := reader.Read(t.Context(), "main", now, nil, nil)
	checkTreeReaderFixture(t, err)
	if !reflect.DeepEqual(r, after.Report.Tree) {
		t.Fatal("archive changed layer/rework statistics")
	}
	report := Report{Version: 1, Session: "main", Tree: r}
	for _, format := range []string{"json", "markdown"} {
		data, err := Encode(report, format)
		if err != nil || strings.Contains(string(data), "sensitive") || !strings.Contains(string(data), "deepseek-v4.1-flash") {
			t.Fatal("unsafe/incomplete export", format, err, string(data))
		}
	}
	t.Log("/analyze Layers fixture:\n" + strings.Join(Lines(report, "Layers", true), "\n"))
}

func TestWorkerTierMissingDescendantKeepsPartialCosts(t *testing.T) {
	dir := t.TempDir()
	f := testsession.WriteWorkerTierTree(t, dir)
	store, err := localfile.New(dir)
	checkTreeReaderFixture(t, err)
	path, err := store.ResolveSessionPath(f.Workers["qwen-no-timing"])
	checkTreeReaderFixture(t, err)
	checkTreeReaderFixture(t, os.Remove(path))
	data, err := NewTreeReader(dir).Read(t.Context(), "main", f.At.Add(time.Hour), nil, nil)
	checkTreeReaderFixture(t, err)
	r := data.Report.Tree
	if !r.Partial || len(r.Sessions) != 8 {
		t.Fatal("missing descendant silently omitted", r)
	}
	for _, g := range r.Layers {
		if g.Model == "qwen3.8-flash" && (g.Unobserved != 1 || g.ListPriceUSD.Unknown != 2 || g.RequestDuration.Unknown != 1 || !g.Usage.Partial) {
			t.Fatal("partial cost/volume presented as complete", g)
		}
	}
}

func TestWorkerTierLegacyRuntimeDerivedFromRecordedResponses(t *testing.T) {
	dir := t.TempDir()
	f := testsession.WriteLegacyWorkerTierTree(t, dir)
	reader := NewTreeReader(dir)
	now := f.At.Add(time.Hour)
	lead, err := reader.Read(t.Context(), f.Lead, now, nil, nil)
	checkTreeReaderFixture(t, err)
	starts := 0
	for _, activity := range lead.Report.Activities {
		if activity.Kind == "child_start" {
			starts++
			if activity.Provider != "" || activity.Model != "" {
				t.Fatal("fixture unexpectedly recorded the resolved start runtime", activity)
			}
		}
	}
	if starts != len(f.Workers) {
		t.Fatal("fixture lost start activities", starts)
	}
	data, err := reader.Read(t.Context(), "main", now, nil, nil)
	checkTreeReaderFixture(t, err)
	r := data.Report.Tree
	var found bool
	for _, g := range r.Layers {
		if g.Layer == "worker" && g.Provider == "opencode-go" && g.Model == "deepseek-v4.1-flash" {
			found = true
			if g.Requests != 3 || g.Sessions != 3 || g.Usage.Input != 2100 || g.Usage.Output != 1300 || g.Usage.CachedInput != 400 || g.Effort != "" || g.OutputTPS.Measured != 3 {
				t.Fatalf("legacy response usage/runtime lost: %+v", g)
			}
		}
	}
	if !found {
		t.Fatalf("missing worker / opencode-go / deepseek-v4.1-flash row: %+v", r.Layers)
	}
	for _, s := range r.Sessions {
		if s.ID == f.Workers["flash-first"] && (s.SelectionSource != "derived-from-responses" || s.LayerSource != "derived" || s.Provider != "opencode-go" || s.Model != "deepseek-v4.1-flash") {
			t.Fatalf("legacy selection source/runtime incorrect: %+v", s)
		}
	}
	for _, format := range []string{"json", "markdown"} {
		data, err := Encode(Report{Version: 1, Session: "main", Tree: r}, format)
		if err != nil || !strings.Contains(string(data), "derived-from-responses") || !strings.Contains(string(data), "deepseek-v4.1-flash") {
			t.Fatalf("missing derived response identity in %s export: %s, %v", format, data, err)
		}
	}
}

func TestWorkerTierResponseIdentityAndModelSwitch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response llm.Response
		activity llm.ActivityRecord
		provider string
	}{
		{name: "catalog", provider: "opencode-go"},
		{name: "response provider", response: llm.Response{Provider: "explicit-response"}, provider: "explicit-response"},
		{name: "usage provider", response: llm.Response{Usage: llm.Usage{Provider: "explicit-usage"}}, provider: "explicit-usage"},
		{name: "response precedes usage and activity", response: llm.Response{Provider: "explicit-response", Usage: llm.Usage{Provider: "explicit-usage"}}, activity: llm.ActivityRecord{Provider: "activity", Model: "deepseek-v4.1-flash"}, provider: "explicit-response"},
		{name: "own model activity", activity: llm.ActivityRecord{Provider: "activity", Model: "deepseek-v4.1-flash"}, provider: "activity"},
		{name: "own response activity", response: llm.Response{ID: "response"}, activity: llm.ActivityRecord{ID: "response", Provider: "activity"}, provider: "activity"},
		{name: "unrelated activity", activity: llm.ActivityRecord{Provider: "activity", Model: "other"}, provider: "opencode-go"},
		{name: "descendant activity", activity: llm.ActivityRecord{Kind: "child_start", Provider: "activity", Model: "deepseek-v4.1-flash"}, provider: "opencode-go"},
		{name: "unknown API model", response: llm.Response{Model: "deepseek-unlisted"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := New("worker")
			a.Apply(host.HistoryItem{Data: sessionstore.HostRecord{Kind: "configuration", Configuration: []byte(`{"Provider":{"provider":"openai-codex","model":{"id":"gpt-6.2-sol"}},"ReasoningEffort":"max"}`)}})
			a.Apply(host.HistoryItem{Data: sessionstore.HostRecord{Kind: sessionstore.HostActivity, Activity: &tc.activity}})
			response := tc.response
			if response.Model == "" {
				response.Model = "deepseek-v4.1-flash"
			}
			response.Usage.AuthMethod = "api_key"
			response.Usage.InputTokens, response.Usage.OutputTokens = 10, 20
			a.Apply(host.HistoryItem{Data: sessionstore.ModelResponse{Response: response}})
			a.Apply(host.HistoryItem{Data: sessionstore.ModelResponse{Response: llm.Response{Model: "qwen3.8-flash", Usage: llm.Usage{AuthMethod: "api_key", InputTokens: 30, OutputTokens: 40}}}})
			r := (&Tree{nodes: []*TreeNode{{acc: a, parent: "lead", template: "worker-max", observed: true}}}).Snapshot(nil)
			if len(r.Layers) != 2 || r.Sessions[0].SelectionSource != "derived-from-responses" || r.Sessions[0].Provider != tc.provider || r.Sessions[0].Model != response.Model || !r.Tasks[0].MixedModels {
				t.Fatalf("response identity/split incorrect: %+v", r)
			}
			for _, g := range r.Layers {
				if g.Requests != 1 || g.Effort != "" || g.RequestDuration.Known || g.RequestDuration.Unknown != 1 {
					t.Fatalf("invented effort/timing or merged models: %+v", g)
				}
				if g.Model == response.Model && (g.Provider != tc.provider || g.Usage.Input != 10 || g.Usage.Output != 20) || g.Model == "qwen3.8-flash" && (g.Provider != "opencode-go" || g.Usage.Input != 30 || g.Usage.Output != 40) {
					t.Fatalf("tokens assigned to the wrong model: %+v", g)
				}
			}
		})
	}
}

func TestWorkerTierSharedRoleModelPreservesRecordedProvider(t *testing.T) {
	for _, provider := range []string{"openai-codex", "opencode-go"} {
		t.Run(provider, func(t *testing.T) {
			a := New("worker")
			a.active = &sessionstore.RuntimeSelection{Provider: provider, Model: "gpt-6-luna", Effort: llm.ReasoningEffortHigh}
			a.Apply(host.HistoryItem{Data: sessionstore.ModelResponse{Response: llm.Response{Model: "gpt-6-luna", Usage: llm.Usage{InputTokens: 10, OutputTokens: 20}}}})
			r := (&Tree{nodes: []*TreeNode{{acc: a, template: "worker-high", observed: true}}}).Snapshot(nil)
			if len(r.Layers) != 1 || r.Layers[0].Provider != provider || r.Layers[0].Usage.Input != 10 || r.Layers[0].Usage.Output != 20 || r.Layers[0].Effort != "high" {
				t.Fatalf("catalog reassigned the role's recorded runtime: %+v", r.Layers)
			}
		})
	}
}

func TestWorkerTierLayersSplitFastRequests(t *testing.T) {
	a := New("root")
	a.Apply(host.HistoryItem{Data: sessionstore.HostRecord{Kind: "configuration", Configuration: []byte(`{"Provider":{"provider":"openai-codex","model":{"id":"gpt-6-luna"}},"ReasoningEffort":"max","Fast":true}`)}})
	for _, sample := range []struct {
		fast                    *bool
		input, output, duration int64
	}{
		{nil, 30, 3, 1_000_000},
		{new(false), 40, 10, 2_000_000},
		{new(true), 50, 30, 1_000_000},
		{new(true), 60, 30, 2_000_000},
	} {
		usage := llm.Usage{InputTokens: sample.input, OutputTokens: sample.output, Fast: sample.fast}
		a.Apply(host.HistoryItem{Data: sessionstore.ModelResponse{Response: llm.Response{
			Usage: usage, Generation: &llm.GenerationStatistics{
				Tokens: llm.ReportedTokens(usage), DurationMicros: sample.duration, Source: "client_clock",
			},
		}}})
	}
	a.Apply(host.HistoryItem{Data: sessionstore.HostRecord{Kind: sessionstore.HostContext, Context: &sessionstore.ContextRecord{
		Usage: &llm.Usage{InputTokens: 20, OutputTokens: 1, Fast: new(true)},
	}}})
	r := (&Tree{nodes: []*TreeNode{{acc: a, observed: true}}}).Snapshot(nil)
	if len(r.Layers) != 3 {
		t.Fatalf("Fast rows: %+v", r.Layers)
	}
	want := map[string]struct {
		requests      int
		input, output int64
		tps           float64
	}{
		"":    {1, 30, 3, 3},
		"off": {1, 40, 10, 5},
		"on":  {3, 130, 61, 20},
	}
	for _, g := range r.Layers {
		expected, ok := want[g.Fast]
		if !ok || g.Provider != "openai-codex" || g.Model != "gpt-6-luna" || g.Effort != "max" ||
			g.Requests != expected.requests || g.Usage.Input != expected.input || g.Usage.Output != expected.output ||
			!g.OutputTPS.Known || g.OutputTPS.Value != expected.tps {
			t.Fatalf("incorrect speed or usage by tier: %+v", g)
		}
		delete(want, g.Fast)
	}
	lines := strings.Join(treeLines(r), "\n")
	for _, label := range []string{"fast on", "fast off", "fast unknown"} {
		if !strings.Contains(lines, "main / openai-codex / gpt-6-luna / max / "+label) {
			t.Fatalf("Layers missing %q:\n%s", label, lines)
		}
	}
}

func TestWorkerTierCompactionVolumeAndLayerSources(t *testing.T) {
	at := time.Unix(1000, 0)
	a := New("main")
	a.Created(at)
	choice := &sessionstore.RuntimeSelection{Provider: "opencode-go", Model: "qwen3.8-flash", Effort: llm.ReasoningEffortMax}
	a.active = choice
	a.Apply(host.HistoryItem{RecordedAt: at.Add(5 * time.Second), Data: sessionstore.HostRecord{Kind: sessionstore.HostContext, Context: &sessionstore.ContextRecord{Conversation: &llm.ConversationRecord{Phase: "compact", StartedAt: at, EndedAt: at.Add(5 * time.Second), Usage: &llm.Usage{InputTokens: 200, OutputTokens: 20}}}}})
	collector := New("collector-child")
	collector.Created(at)
	collector.metrics.selection = choice
	unknown := New("custom-child")
	unknown.Created(at)
	unknown.metrics.selection = choice
	a.metrics.starts["collector"] = childStart{layer: "collector", startedAt: at}
	tree := &Tree{nodes: []*TreeNode{{acc: a, observed: true}, {acc: collector, parent: "main", handle: "collector", template: "renamed-template", observed: true}, {acc: unknown, parent: "main", handle: "custom", template: "custom", observed: true}}}
	r := tree.Snapshot(nil)
	if r.Sessions[0].Requests[0].Kind != "compaction" || r.Sessions[0].Requests[0].Usage.Input != 200 || r.Sessions[0].FirstResponse.Known {
		t.Fatal("compaction hidden or mistaken for first response", r.Sessions[0])
	}
	if r.Sessions[1].Layer != "collector" || r.Sessions[1].LayerSource != "measured" || r.Sessions[2].Layer != "unknown" || r.Sessions[2].LayerSource != "derived" {
		t.Fatal("recorded layer reinterpreted / custom guessed", r.Sessions)
	}
}

func TestWorkerTierUnknownWaitAndNoReviewDenominator(t *testing.T) {
	m := newSessionMetrics("worker")
	at := time.Unix(1000, 0)
	m.apply(host.HistoryItem{RecordedAt: at, Data: sessionstore.HostRecord{Activity: &llm.ActivityRecord{Kind: "usage_limit_wait", StartedAt: at, RetryAt: at.Add(time.Hour)}}}, nil)
	if wait := m.waitMetric(true); wait.Known || wait.Unknown != 1 {
		t.Fatal("planned retry mistaken for measured wait", wait)
	}
	m.apply(host.HistoryItem{RecordedAt: at.Add(10 * time.Second), Data: sessionstore.HostRecord{Activity: &llm.ActivityRecord{Kind: "usage_limit_wait"}}}, nil)
	if wait := m.waitMetric(true); !wait.Known || wait.Value != 10 || wait.Derived != 1 {
		t.Fatal("legacy activity timestamp not derived", wait)
	}
	r := TreeReport{Sessions: []SessionMetric{{ID: "a", ParentID: "p", Layer: "worker", LayerSource: "derived", ModelKey: ModelKey{Model: "m"}, Observed: true, StartedAt: at, EndedAt: at.Add(time.Second), Finish: "completed", title: "same"}, {ID: "b", ParentID: "p", Layer: "worker", ModelKey: ModelKey{Model: "m"}, Observed: true, StartedAt: at.Add(2 * time.Second), EndedAt: at.Add(3 * time.Second), Finish: "completed", title: "same"}}}
	r.buildTasks()
	r.aggregate()
	if w := r.Workers[0]; w.Rework.Redelegated != 1 || w.Rework.Unreviewed != 2 || w.Rework.Reviewed != 0 || w.Rework.ReworkRate.Known {
		t.Fatal("inference manufactured an explicit review denominator", w)
	}
}

func TestAnalyzeShowsActiveUsageReset(t *testing.T) {
	a := New("main")
	at := time.Unix(1000, 0)
	until := at.Add(time.Hour)
	tree := &Tree{nodes: []*TreeNode{{acc: a, observed: true}}}
	record := func(at, retryAt time.Time) {
		a.Apply(host.HistoryItem{RecordedAt: at, Data: sessionstore.HostRecord{
			Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{Kind: "usage_limit_wait", StartedAt: at, RetryAt: retryAt},
		}})
	}
	check := func(at, want time.Time) {
		t.Helper()
		report := tree.Report(at, nil)
		for _, view := range []string{"Overview", "Usage", "Layers"} {
			lines := strings.Join(Lines(report, view, true), "\n")
			if (!want.IsZero() && !strings.Contains(lines, llm.UsageLimitWaiting(want))) ||
				(!want.Equal(until) && strings.Contains(lines, llm.UsageLimitWaiting(until))) {
				t.Fatalf("%s reset = %v\n%s", view, want, lines)
			}
		}
	}
	record(at, until)
	check(at, until)
	updated := until.Add(time.Hour)
	tree.nodes[0].liveUsageRetryAt = updated
	check(at, updated)
	tree.nodes[0].liveUsageRetryAt = time.Time{}
	record(updated, time.Time{})
	check(updated, time.Time{})
}

func TestWorkerTierModelSwitchAndMixedRework(t *testing.T) {
	a := New("root")
	at := time.Unix(1000, 0)
	a.Created(at)
	a.Apply(host.HistoryItem{Data: sessionstore.HostRecord{Kind: "configuration", Configuration: []byte(`{"Provider":{"provider":"opencode-go","model":{"id":"deepseek-v4.1-flash"}},"ReasoningEffort":"max"}`)}})
	a.Apply(host.HistoryItem{Data: sessionstore.ModelResponse{Response: llm.Response{Usage: llm.Usage{InputTokens: 10, OutputTokens: 20}}}})
	a.Apply(host.HistoryItem{Data: sessionstore.HostRecord{Kind: sessionstore.HostRuntimeApplied, Selection: &sessionstore.RuntimeSelection{Provider: "other", Model: "changed", Effort: llm.ReasoningEffortLow}}})
	a.Apply(host.HistoryItem{Data: sessionstore.ModelResponse{Response: llm.Response{Usage: llm.Usage{InputTokens: 30, OutputTokens: 40}}}})
	r := (&Tree{nodes: []*TreeNode{{acc: a, observed: true}}}).Snapshot(nil)
	if len(r.Layers) != 2 || r.Layers[0].Requests+r.Layers[1].Requests != 2 {
		t.Fatal("model switch reassigned earlier requests", r.Layers)
	}
	s := []SessionMetric{{ID: "a", ParentID: "p", Layer: "worker", ModelKey: ModelKey{Model: "fast"}, Observed: true, StartedAt: at, EndedAt: at.Add(time.Second), Finish: "completed", Review: "reject", RejectionEvents: 1, title: "task"}, {ID: "b", ParentID: "p", Layer: "worker", ModelKey: ModelKey{Model: "slow"}, Observed: true, StartedAt: at.Add(2 * time.Second), EndedAt: at.Add(3 * time.Second), Finish: "completed", Review: "accept", title: "task"}}
	r = &TreeReport{Sessions: s}
	r.buildTasks()
	r.aggregate()
	if len(r.Tasks) != 1 || !r.Tasks[0].MixedModels || r.Tasks[0].Model != "fast" {
		t.Fatal("mixed-model task split or attributed to successful retry", r.Tasks)
	}
}

func TestWorkerTierPricesUnknownAndPeak(t *testing.T) {
	u := llm.Usage{InputTokens: 1000, CachedInputTokens: 200, OutputTokens: 600}
	k := ModelKey{Provider: "opencode-go", Model: "deepseek-v4.1-flash"}
	at := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	base, ok := listPrice(k, u, at)
	if !ok || math.Abs(base-.0004806) > 1e-10 {
		t.Fatal("incorrect list price", base, ok)
	}
	peak, ok := listPrice(k, u, at.Add(-10*time.Hour))
	if !ok || peak != 2*base {
		t.Fatal("lost advertised multiplier", peak, base)
	}
	u.Unknown = []llm.UsageField{llm.UsageCachedInput}
	if _, ok := listPrice(k, u, at); ok {
		t.Fatal("priced unknown cached reads")
	}
	data, err := json.Marshal(Report{Tree: &TreeReport{Layers: []LayerModel{{OutputTPS: Metric{Unknown: 1}}}}})
	if err != nil || !strings.Contains(string(data), `"Known":false`) {
		t.Fatal("unknown lost in JSON", err, string(data))
	}
}

func TestTreeReaderResumesValidatedPrefixAfterBadTail(t *testing.T) {
	const root session.ID = "root"
	dir := t.TempDir()
	store, err := localfile.New(dir)
	checkTreeReaderFixture(t, err)
	snapshot, err := store.Create(t.Context(), root)
	checkTreeReaderFixture(t, err)
	treeReaderResponse(t, store, root, "head", "", "openai-codex", "test", 10, 0)
	reader := NewTreeReader(dir)
	now := snapshot.Session.CreatedAt.Add(time.Hour)
	check := func(wantInput int64, wantTurns int) {
		t.Helper()
		data, err := reader.Read(t.Context(), root, now, nil, nil)
		checkTreeReaderFixture(t, err)
		if r := data.Report; r.Usage.Input != wantInput || len(r.Turns) != wantTurns || r.Tree.Partial {
			t.Fatal("incremental replay lost or duplicated history", r.Usage, r.Turns, r.Tree.Partial)
		}
	}
	check(10, 1)
	treeReaderResponse(t, store, root, "tail", "head", "openai-codex", "test", 20, 0)
	path, err := store.ResolveSessionPath(root)
	checkTreeReaderFixture(t, err)
	valid, err := os.Stat(path)
	checkTreeReaderFixture(t, err)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	checkTreeReaderFixture(t, err)
	// The valid new records precede a fully written record with a hole.
	const bad = `{"type":"item","data":{"Item":{"Sequence":6,"RecordedAt":"2026-01-01T00:00:00Z","Kind":"turn","Data":{"ID":"last","PreviousTurnID":"tail","Type":"regular"}}}}`
	_, err = f.WriteString(bad + "\n")
	checkTreeReaderFixture(t, err)
	checkTreeReaderFixture(t, f.Close())
	for range 2 {
		if _, err := reader.Read(t.Context(), root, now, nil, nil); err == nil || !strings.Contains(err.Error(), "sequence 6, want 5") {
			t.Fatalf("accepted a hole in the canonical prefix: %v", err)
		}
	}
	checkTreeReaderFixture(t, os.Truncate(path, valid.Size()))
	treeReaderResponse(t, store, root, "last", "tail", "openai-codex", "test", 30, 0)
	check(60, 3)
	check(60, 3)
}
