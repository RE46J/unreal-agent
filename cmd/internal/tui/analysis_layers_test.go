package tui

import (
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func TestLayersFollowsAppliedMainUnlessPinned(t *testing.T) {
	a := &analysis.OrchestrationReport{Actors: []analysis.Executor{{Periods: []analysis.RoleInterval{
		{ID: "first", ModelKey: analysis.ModelKey{Provider: "p", Model: "A"}, Closed: true, Samples: 1, Usage: viewer.Usage{Known: true, Input: 51}},
		{ID: "second", ModelKey: analysis.ModelKey{Provider: "p", Model: "B"}},
	}}}}
	w := &analysis.WorkLinks{Attempts: []analysis.WorkAttempt{{Work: "w", OrderedInterval: "first", OriginInterval: "first", Outcome: "completed"}}, Judgments: []analysis.WorkJudgment{{Interval: "second", Decision: "accept", By: "parent"}}}
	r := analysis.Report{Tree: &analysis.TreeReport{Orchestration: a, Work: w}}
	p := &analysisScreen{view: "Layers", report: &r}
	render := func(want ...string) {
		t.Helper()
		var lines []string
		for _, row := range analysisRows(r, analysisTarget{view: "Layers", ja: true, width: 85, layers: p.layers}, Theme{Plain: true}) {
			lines = append(lines, row.plain())
		}
		text := strings.Join(lines, "\n")
		for _, q := range want {
			if !strings.Contains(text, q) {
				t.Fatalf("missing %q in %q", q, text)
			}
		}
	}
	render("現在 #2", "実績なし", "受入 1")
	p.key(Key{Text: "["}, Frame{})
	render("履歴 #1", "入力 51", "直接委譲 1", "受入 0")
	a.Actors[0].Periods[1].Closed = true
	a.Actors[0].Periods = append(a.Actors[0].Periods, analysis.RoleInterval{ID: "third", ModelKey: analysis.ModelKey{Provider: "p", Model: "A"}, Samples: 1, Usage: viewer.Usage{Known: true, Input: 12}})
	render("履歴 #1", "入力 51")
	p.key(Key{Text: "]"}, Frame{})
	render("履歴 #2")
	p.key(Key{Text: "0"}, Frame{})
	render("現在 #3", "入力 12")
	p.key(Key{Text: "g"}, Frame{})
	render("適用構成別", "入力 63")
	p.key(Key{Text: "W"}, Frame{})
	render("仕事 1", "試行 1")
}

func TestAnalysisResearchExportOptions(t *testing.T) {
	for i, name := range []string{"JSON", "Markdown", "Research JSON", "CSV"} {
		p := &analysisScreen{picker: analyzePicker("Export")}
		p.key(Key{Name: "enter"}, Frame{})
		for range i {
			p.key(Key{Name: "down"}, Frame{})
		}
		if got, closed := p.key(Key{Name: "enter"}, Frame{}); closed || got != name {
			t.Fatalf("export %q got %q", name, got)
		}
	}
}
