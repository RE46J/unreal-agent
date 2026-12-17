package tui

import (
	"context"
	"os"
	"reflect"
	"slices"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

type analysisTarget struct {
	layers  layerSelection
	view    string
	width   int
	ja, raw bool
}

type analysisScreen struct {
	layers  layerSelection
	ctx     context.Context
	cancel  context.CancelFunc
	picker  *Picker
	view    string
	offset  int
	ja, raw bool

	report   *analysis.Report
	rendered analysisTarget
	rows     []line
	problem  string

	selection              uint64
	cancelRead             context.CancelFunc
	version, viewerVersion uint64
	nextRead, refreshAt    time.Time
}

type analysisUpdate struct {
	screen    *analysisScreen
	selection uint64
	report    *analysis.Report
	target    analysisTarget
	rows      []line
	refreshAt time.Time
	err       error
}

func openAnalysis(ctx context.Context) *analysisScreen {
	ctx, cancel := context.WithCancel(ctx)
	return &analysisScreen{ctx: ctx, cancel: cancel, picker: analyzePicker(""), ja: analysisJapanese(os.Getenv)}
}

func (p *analysisScreen) clearSheet() {
	if p.cancelRead != nil {
		p.cancelRead()
		p.cancelRead = nil
	}
	p.selection++
	p.report, p.rows, p.problem = nil, nil, ""
	p.rendered = analysisTarget{}
	p.nextRead, p.refreshAt = time.Time{}, time.Time{}
}

func (p *analysisScreen) request(readReport func(context.Context, time.Time, viewer.PanelSnapshot, viewer.AnalysisView) (analysis.Report, error), readUsage func(context.Context, time.Duration, viewer.AnalysisView) (subagent.UsageReport, error), s Snapshot, v viewer.PanelSnapshot, theme Theme, now time.Time, width int, updates chan<- analysisUpdate) {
	if p.picker != nil || p.view == "" {
		return
	}
	target := analysisTarget{layers: p.layers, view: p.view, width: width, ja: p.ja, raw: p.raw}
	if p.rendered != target {
		p.rendered, p.rows = analysisTarget{}, nil
	}
	if p.cancelRead != nil {
		return
	}
	expired := !p.refreshAt.IsZero() && !now.Before(p.refreshAt)
	read := !now.Before(p.nextRead) && (p.report == nil || p.version != s.Version || p.viewerVersion != v.Version || expired)
	render := p.report != nil && p.rendered != target
	if !read && !render {
		return
	}
	ctx, cancel := context.WithCancel(p.ctx)
	p.cancelRead = cancel
	report, selection := p.report, p.selection
	if read {
		p.version, p.viewerVersion = s.Version, v.Version
		p.nextRead = now.Add(time.Second)
	}
	go func() {
		view := viewer.AnalysisView{View: target.view, Raw: target.raw}
		result := analysisUpdate{screen: p, selection: selection, target: target}
		if read {
			r, err := readReport(ctx, now, v, view)
			result.err = err
			if err == nil && ctx.Err() == nil {
				if readUsage != nil && (view.View == "Usage" || view.View == "Agents") {
					if ledger, err := readUsage(ctx, time.Hour, view); err == nil {
						r.Ledger = &ledger
					}
				}
				for _, w := range r.SubscriptionUsage {
					if w.ResetsAt.After(now) && (result.refreshAt.IsZero() || w.ResetsAt.Before(result.refreshAt)) {
						result.refreshAt = w.ResetsAt
					}
				}
				if view.View != "Overview" && view.View != analysis.SubscriptionUsageView {
					r.SubscriptionUsage = nil
				}
				report, result.report = &r, &r
			}
		}
		if ctx.Err() != nil {
			return
		}
		if report != nil {
			result.rows = analysisRows(*report, target, theme)
		}
		if ctx.Err() != nil {
			return
		}
		select {
		case updates <- result:
		case <-ctx.Done():
		}
	}()
}

func (p *analysisScreen) accept(result analysisUpdate, now time.Time, width int) {
	if result.selection != p.selection {
		return
	}
	p.cancelRead()
	p.cancelRead = nil
	if result.err != nil {
		p.problem = safeDiagnostic(result.err.Error())
		p.refreshAt = now.Add(30 * time.Second)
	}
	if result.report != nil {
		p.problem = ""
		p.refreshAt = now.Add(30 * time.Second)
		if result.refreshAt.After(now) && result.refreshAt.Before(p.refreshAt) {
			p.refreshAt = result.refreshAt
		}
		p.report = result.report
	}
	if result.target.width == width {
		p.rendered, p.rows = result.target, result.rows
	}
}

func (m *Model) readAnalysisScreen(ctx context.Context, read func(context.Context, time.Time, []viewer.Row, viewer.AnalysisView) (analysis.TreeData, error), now time.Time, rows []viewer.Row, observations llm.SubscriptionObservations, view viewer.AnalysisView) (analysis.Report, error) {
	data, err := read(ctx, now, rows, view)
	if err != nil {
		return analysis.Report{}, err
	}
	r := data.Report
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return analysis.Report{}, err
	}
	latest := slices.Clone(m.state.SubscriptionUsage)
	latest.Merge(data.Subscription)
	if !reflect.DeepEqual(latest, m.state.SubscriptionUsage) {
		m.state.SubscriptionUsage = latest
		m.state.Version++
	}
	live := m.analysisLive()
	if view.View != "Context" {
		live.contextPackage = nil
	}
	if view.View != "Errors" {
		live.diagnostics, live.failure = nil, analysis.Event{}
	}
	if view.View != "Time" && view.View != "Overview" {
		live.pending, live.running, live.waiting = nil, false, false
	}
	live.apply(&r, observations)
	// apply serves Export as well. Keep only live additions read by this sheet.
	r.Elapsed, r.Errors, r.Usage, r.Resync = viewer.Duration{}, analysis.Errors{}, viewer.Usage{}, false
	if view.View != "Overview" {
		r.UsageRetryAt = time.Time{}
	}
	if view.View != "Time" || !view.Raw {
		r.Timeline = nil
	}
	if d := r.Dashboard; d != nil && view.View != "Overview" {
		d.Approval = false
		if view.View != "Time" || view.Raw {
			d.State = ""
		}
	}
	return r, nil
}

func renderAnalysisScreen(u UIState, l layout, view ViewMode) Frame {
	f := Frame{Width: l.width, Height: l.height, View: view}
	p := u.analysis
	if l.height == 0 {
		return f
	}
	var rows []line
	labels := analysisPainter{theme: u.Theme, ja: p.ja}
	arrows := u.Theme.symbol("↑↓", "Up/Down")
	footer := ""
	if p.picker != nil {
		l.text = max(1, l.width-2)
		picker := *p.picker
		footer = arrows + labels.tr(" select   Enter open   Esc chat", " 選択   Enter 開く   Esc チャット")
		if picker.Kind == "analyze" && p.ja {
			picker.Title = "分析"
			picker.Options = make([]string, len(p.picker.Options))
			for i, v := range p.picker.Options {
				picker.Options[i] = analysisViewName(v, true)
			}
		}
		if picker.Kind == "export" {
			picker.Title = analysisQuestion("Export", p.ja)
			picker.Hint = labels.tr("metadata/statistics only", "メタデータと統計")
			footer = labels.tr("Enter export   Esc views", "Enter 書き出す   Esc 一覧")
		}
		rows, f.PickerOffset = pickerRows(&picker, u, l, max(1, l.height-1))
	} else {
		rows = append(rows, textLine(analysisQuestion(p.view, p.ja), strong))
		title := labels.tr("Analysis", "分析") + u.Theme.symbol(" · ", " / ") + analysisViewName(p.view, p.ja)
		footer = title + "   " + labels.tr("Esc/Enter views", "Esc/Enter 一覧")
		if p.view == "Layers" {
			footer = labels.tr("[ ] interval   0 live   G group   W work   Esc views", "[ ] 区間   0 現在   G 構成別   W 仕事   Esc 一覧")
		}
		if p.view == "Time" {
			if p.raw {
				footer += labels.tr("   E time", "   E 時間")
			} else {
				footer += labels.tr("   E events", "   E イベント")
			}
		}
		footer += "   " + arrows + "/PgUp/PgDn"
		if p.rendered.view == p.view && p.rendered.width == l.width && p.rendered.raw == p.raw {
			f.SheetHeight = max(0, l.height-2)
			f.SheetOffset = min(p.offset, max(0, len(p.rows)-max(1, f.SheetHeight)))
			rows = append(rows, p.rows[f.SheetOffset:min(len(p.rows), f.SheetOffset+f.SheetHeight)]...)
		}
	}
	if p.problem != "" && len(rows) < l.height-1 {
		rows = append(rows, textLine(p.problem, warningStyle))
	} else if (p.picker == nil && len(rows) <= 1) && len(rows) < l.height-1 {
		rows = append(rows, textLine(labels.tr("Reading analysis…", "分析を読み込み中…"), meta))
	}
	for _, row := range rows[:min(len(rows), l.height)] {
		f.Lines = append(f.Lines, row.clip(l.width).paint(u.Theme))
	}
	if l.height > 1 {
		for len(f.Lines) < l.height-1 {
			f.Lines = append(f.Lines, "")
		}
		f.Lines = append(f.Lines, textLine(footer, meta).clip(l.width).paint(u.Theme))
	}
	f.CursorY = len(f.Lines) - 1
	return f
}

func (p *analysisScreen) key(key Key, frame Frame) (export string, close bool) {
	if key.Paste {
		return "", false
	}
	if p.picker != nil {
		switch key.Name {
		case "escape":
			if p.picker.Kind != "export" {
				return "", true
			}
			p.picker = analyzePicker("Export")
		case "up":
			p.picker.move(-1)
		case "down", "tab":
			p.picker.move(1)
		case "pageup":
			p.picker.move(-max(1, frame.Height-3))
		case "pagedown":
			p.picker.move(max(1, frame.Height-3))
		case "enter":
			option := p.picker.Options[p.picker.Selection]
			if p.picker.Kind == "export" {
				return option, false
			}
			if option == "Export" {
				p.picker = &Picker{Kind: "export", Title: "Export · metadata/statistics only", Options: []string{"JSON", "Markdown", "Research JSON", "CSV"}}
			} else {
				p.clearSheet()
				p.layers = layerSelection{}
				p.view, p.picker, p.offset, p.raw = option, nil, 0, false
			}
		}
		return "", false
	}
	if key.Name == "escape" || key.Name == "enter" {
		p.clearSheet()
		p.picker, p.view = analyzePicker(p.view), ""
		return "", false
	}
	if p.view == "Layers" && p.layerKey(key) {
		return "", false
	}
	if p.view == "Time" && (key.Text == "e" || key.Text == "E") {
		p.clearSheet()
		p.raw, p.offset = !p.raw, 0
		return "", false
	}
	step := max(1, frame.SheetHeight)
	delta := map[string]int{"up": -1, "down": 1, "pageup": -step, "pagedown": step, "wheelup": -3, "wheeldown": 3}[key.Name]
	p.offset = max(0, p.offset+delta)
	return "", false
}
