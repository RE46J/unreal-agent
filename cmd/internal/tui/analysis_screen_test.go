package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func TestAnalysisSheetSwitchRefreshAndResize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := openAnalysis(t.Context())
		defer p.cancel()
		s, v, theme := Snapshot{}, viewer.PanelSnapshot{}, Theme{Plain: true}
		updates := make(chan analysisUpdate, 1)
		var requested, ledgers []viewer.AnalysisView
		var fail bool
		read := func(_ context.Context, now time.Time, _ viewer.PanelSnapshot, view viewer.AnalysisView) (analysis.Report, error) {
			requested = append(requested, view)
			if fail {
				return analysis.Report{}, errors.New("read failed")
			}
			r := analysisFixture()
			r.At = now
			return (analysis.TreeData{Report: r}).Screen(view).Report, nil
		}
		ledger := func(_ context.Context, _ time.Duration, view viewer.AnalysisView) (subagent.UsageReport, error) {
			ledgers = append(ledgers, view)
			return subagent.UsageReport{}, nil
		}
		request := func(width int) {
			p.request(read, ledger, s, v, theme, time.Now(), width, updates)
			synctest.Wait()
		}
		choose := func(want string) {
			for i, option := range p.picker.Options {
				if option == want {
					p.picker.Selection = i
					p.key(Key{Name: "enter"}, Frame{})
					return
				}
			}
			t.Fatal("no picker option", want)
		}
		request(80)
		if len(requested) != 0 || len(updates) != 0 {
			t.Fatal("picker fetched hidden data", requested)
		}
		choose("Time")
		request(80)
		wall := <-updates
		p.accept(wall, time.Now(), 80)
		if p.report == nil || len(p.report.Timeline) != 0 || p.rendered.raw {
			t.Fatal("did not read the wall clock alone")
		}
		if now := time.Now(); nextRender(s, UIState{analysis: p, Now: now}, ViewChat) != now.Add(30*time.Second) {
			t.Fatal("wall sheet did not schedule a refresh")
		}
		// Leave a completed refresh result unconsumed before switching modes.
		// Its arrival must not replace the new sheet or affect its loading state.
		s.Version++
		time.Sleep(time.Second)
		request(80)
		old := <-updates
		p.key(Key{Text: "e"}, Frame{})
		request(80)
		p.accept(old, time.Now(), 80)
		if p.report != nil || p.rows != nil || p.cancelRead == nil {
			t.Fatal("old Time result affected the Raw sheet")
		}
		raw := <-updates
		p.accept(raw, time.Now(), 160) // terminal resized while reading
		if p.report == nil || p.rows != nil || !p.raw || len(p.report.Timeline) == 0 || len(p.report.Dashboard.Wall.Spans) != 0 {
			t.Fatal("wrong-width rows or a non-selected report were retained")
		}
		request(160)
		p.accept(<-updates, time.Now(), 160)
		if len(requested) != 3 || requested[0] != (viewer.AnalysisView{View: "Time"}) || requested[2] != (viewer.AnalysisView{View: "Time", Raw: true}) ||
			p.rendered.width != 160 || !p.rendered.raw || len(p.rows) == 0 || len(ledgers) != 0 {
			t.Fatal("width-only change fetched data or lost Raw rendering", requested, p.rendered, ledgers)
		}
		p.key(Key{Name: "escape"}, Frame{})
		request(160)
		p.accept(raw, time.Now(), 160)
		if p.report != nil || p.rows != nil || len(requested) != 3 {
			t.Fatal("picker retained or refetched a previous sheet")
		}
		choose("Usage")
		request(160)
		p.accept(<-updates, time.Now(), 160)
		if len(ledgers) != 1 || ledgers[0].View != "Usage" || p.report.Ledger == nil {
			t.Fatal("Usage did not fetch just its own ledger", ledgers)
		}
		fail = true
		time.Sleep(30 * time.Second)
		request(160)
		p.accept(<-updates, time.Now(), 160)
		if p.report == nil || len(p.rows) == 0 || !strings.Contains(p.problem, "read failed") || len(ledgers) != 1 {
			t.Fatal("a refresh error lost the visible report or fetched a ledger", p.problem, ledgers)
		}
	})
}
