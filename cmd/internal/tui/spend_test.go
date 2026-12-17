package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	ledgerusage "github.com/unreallabsai/unreal-agent/harness/usage"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func TestReportedChargesAndBudgetOverrunInAnalysis(t *testing.T) {
	now := time.Now()
	var b ledgerusage.WindowBuilder
	for _, c := range []llm.Charge{
		{Currency: "USD", BillingSource: "go", Charged: new(0.6)},
		{Currency: "USD", BillingSource: "go-plus", Charged: new(1.2)},
	} {
		b.Add("worker", ledgerusage.Sample{At: now, Provider: "opencode-go", Model: "deepseek", Calls: 1, Charge: &c})
	}
	r := analysis.Report{At: now, Dashboard: &analysis.Dashboard{Children: []analysis.ChildSignal{{ID: "w", Title: "Monitor", State: "running"}}},
		Ledger: &subagent.UsageReport{All: b.Window(), Spend: []ledgerusage.Spend{{Provider: "opencode-go", Currency: "USD", Hourly: new(6.1)}},
			Sessions: []subagent.SessionUsage{{ID: "w", BudgetSteps: 1, Subtree: ledgerusage.Totals{Calls: 2}}}}}
	for _, tc := range []struct {
		view string
		want []string
	}{
		{"Usage", []string{"deepseek / worker · go · $0.600 · $0.600000/call", "go-plus · $1.200 · $1.200000/call", "EMA $6.10/h"}},
		{"Agents", []string{"Calls / budget", "! 2/1"}},
	} {
		var text strings.Builder
		for _, row := range analysisRows(r, analysisTarget{view: tc.view, width: 120}, Theme{}) {
			text.WriteString(row.plain() + "\n")
		}
		for _, want := range tc.want {
			if !strings.Contains(text.String(), want) {
				t.Fatalf("%s omitted %q:\n%s", tc.view, want, text.String())
			}
		}
	}
}

func TestUsageShowsSpendAndAllowanceEvenOnNarrowScreens(t *testing.T) {
	now := time.Now()
	s := Snapshot{SubscriptionUsage: llm.SubscriptionObservations{{Provider: "openai-codex", ObservedAt: now,
		SubscriptionUsage: llm.SubscriptionUsage{Window: "primary", ResetsAt: now.Add(time.Hour), UsedPercent: new(13.0), WindowMinutes: new(int64(300))}}}}
	u := UIState{Now: now, Spend: []ledgerusage.Spend{{Provider: "opencode-go", Currency: "USD", Today: new(87.8), Hourly: new(6.1)}}}
	footer := statisticsBar(s, u, makeLayout(190, 24)).plain()
	if strings.Contains(footer, "ChatGPT") || strings.Contains(footer, "$87.8") {
		t.Fatal(footer)
	}
	wide := usagePanelText(s, u, makeLayout(190, 24)).plain()
	if !strings.Contains(wide, "ChatGPT") || !strings.Contains(wide, "OpenCode Go 今日 $87.8 · $6.1/h") {
		t.Fatal(wide)
	}
	narrow := usagePanelText(s, u, makeLayout(75, 24)).plain()
	if !strings.Contains(narrow, "ChatGPT") || !strings.Contains(narrow, "OpenCode Go") {
		t.Fatal(narrow)
	}
}

func TestRunSpendPollingIsSeparateFromExplicitAnalyze(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys := make(chan Key, 2)
		out := &screenObserver{}
		done := make(chan error, 1)
		start := time.Now()
		var mu sync.Mutex
		var spendCalls, usageCalls []time.Duration
		reads := func() ([]time.Duration, []time.Duration) {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(spendCalls), slices.Clone(usageCalls)
		}
		go func() {
			done <- Run(t.Context(), Config{
				Client: newFake(), ID: "s", Keys: keys, Output: out, Theme: &Theme{Plain: true},
				InitialView: ViewChat, Size: func() (int, int) { return 150, 24 },
				Spend: func(context.Context) ([]ledgerusage.Spend, error) {
					mu.Lock()
					defer mu.Unlock()
					spendCalls = append(spendCalls, time.Since(start))
					switch len(spendCalls) {
					case 1:
						return []ledgerusage.Spend{{Provider: "opencode-go", Currency: "USD", Today: new(87.8)}}, nil
					case 2:
						return nil, errors.New("temporarily unavailable")
					default:
						return nil, nil
					}
				},
				AnalysisUsage: func(_ context.Context, since time.Duration, view viewer.AnalysisView) (subagent.UsageReport, error) {
					if view.View != "Usage" {
						t.Errorf("unexpected ledger view %q", view.View)
					}
					mu.Lock()
					usageCalls = append(usageCalls, since)
					mu.Unlock()
					return subagent.UsageReport{Root: "s", Since: since.String()}, nil
				},
			})
		}()
		defer func() {
			keys <- Key{Name: "detach"}
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()
		const footer = "OpenCode Go 今日 $87.8"
		synctest.Wait()
		if calls, _ := reads(); len(calls) != 0 || strings.Contains(out.text(), footer) {
			t.Fatal("charges shown when panel closed", out.text())
		}
		keys <- Key{Text: "/usage"}
		keys <- Key{Name: "enter"}
		synctest.Wait()
		spendReads, usageReads := reads()
		if len(spendReads) != 1 || spendReads[0] != 0 || len(usageReads) != 0 || !strings.Contains(out.text(), footer) {
			t.Fatalf("startup: Spend=%v Usage=%v\n%s", spendReads, usageReads, out.text())
		}
		time.Sleep(15*time.Second - time.Nanosecond)
		synctest.Wait()
		spendReads, usageReads = reads()
		if len(spendReads) != 1 || len(usageReads) != 0 {
			t.Fatalf("early poll: Spend=%v Usage=%v", spendReads, usageReads)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		spendReads, usageReads = reads()
		if len(spendReads) != 2 || spendReads[1] != 15*time.Second || len(usageReads) != 0 || !strings.Contains(out.text(), footer) {
			t.Fatalf("failed poll should keep the footer: Spend=%v Usage=%v\n%s", spendReads, usageReads, out.text())
		}
		time.Sleep(15 * time.Second)
		synctest.Wait()
		spendReads, usageReads = reads()
		if len(spendReads) != 3 || spendReads[2] != 30*time.Second || len(usageReads) != 0 || strings.Contains(out.text(), footer) {
			t.Fatalf("successful empty poll should clear the footer: Spend=%v Usage=%v\n%s", spendReads, usageReads, out.text())
		}
		keys <- Key{Name: "escape"}
		synctest.Wait()
		time.Sleep(16 * time.Second)
		synctest.Wait()
		if calls, _ := reads(); len(calls) != 3 {
			t.Fatalf("closed /usage kept polling: %v", calls)
		}
		keys <- Key{Text: "/analyze"}
		keys <- Key{Name: "enter"}
		synctest.Wait()
		if _, usageReads = reads(); len(usageReads) != 0 {
			t.Fatalf("analysis picker accessed ledger: %v", usageReads)
		}
		keys <- Key{Name: "down"}
		keys <- Key{Name: "enter"}
		synctest.Wait()
		spendReads, usageReads = reads()
		if len(usageReads) != 1 || usageReads[0] != time.Hour || len(spendReads) != 3 {
			t.Fatalf("explicit /analyze: Spend=%v Usage=%v", spendReads, usageReads)
		}
	})
}
