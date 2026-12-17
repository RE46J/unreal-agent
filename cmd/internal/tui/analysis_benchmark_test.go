//go:build linux || darwin

package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"github.com/unreallabsai/unreal-agent/internal/testsession"
)

func benchmarkAnalysisHistory(b *testing.B) (*Model, *viewer.Panel, viewer.Remote) {
	b.Helper()
	dir := b.TempDir()
	for name, data := range testsession.StartupLogs(b, dir, map[string]any{}) {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			b.Fatal(err)
		}
	}
	h, err := host.New(b.Context(), host.Config{Directory: dir, Build: func(ctx context.Context, _ session.ID) (host.Runtime, error) {
		return host.Runtime{Builder: contextbuilder.NewBuilder(), LLM: startupAdapter{}, Tools: tool.NewRegistry(tool.StaticTranslators{}), Operations: operation.NewLocalOperationManager(ctx)}, nil
	}})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { h.Close() })
	owner, err := h.Resume(b.Context(), host.Options{ID: "main"})
	if err != nil {
		b.Fatal(err)
	}
	socketDir, err := os.MkdirTemp("", "ua-analysis-")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { os.RemoveAll(socketDir) })
	socket := filepath.Join(socketDir, "host.sock")
	server, err := gateway.StartSessionCommands(b.Context(), socket, gateway.Config{Host: h, Extension: analysisTestExtension(h, dir)})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { server.Close() })
	client := gateway.NewClient(socket)
	b.Cleanup(func() { client.Close() })
	remote := viewer.Remote{ParentID: owner.ID, Parent: client, Call: client.Extension, CallPages: client.ExtensionPages}
	panel := viewer.NewPanel(b.Context(), owner.ID, viewer.NewClient(remote, viewer.New(viewer.SubagentOptions()), remote))
	b.Cleanup(panel.Close)
	tail, err := owner.InspectBefore(0, historyPageItems)
	if err != nil || !tail.History.Older {
		b.Fatal("expected a lazy transcript", err)
	}
	m := NewModel(owner.ID)
	if err := m.seedTail(tail); err != nil {
		b.Fatal(err)
	}
	return m, panel, remote
}

// BenchmarkAnalysisHistory measures opening analysis from a lazy transcript over
// a Unix socket, through the report used for the first Overview. Setup and
// Host resume are outside the measurement.
func BenchmarkAnalysisHistory(b *testing.B) {
	m, panel, remote := benchmarkAnalysisHistory(b)
	readAnalysis := analysisTestScreen(remote.ReadAnalysis)
	var cold, warm time.Duration
	for b.Loop() {
		start := time.Now()
		now := time.Now()
		v := panel.Snapshot(now)
		report, err := m.readAnalysisScreen(b.Context(), readAnalysis, now, v.Rows, v.SubscriptionUsage, viewer.AnalysisView{View: "Overview"})
		if err != nil {
			b.Fatal(err)
		}
		if report.Tree == nil || report.Tree.Partial || report.Dashboard == nil || len(report.Dashboard.Usage) != 12001 || len(report.Turns) != 0 {
			b.Fatal("incomplete Overview", report.Tree)
		}
		if cold == 0 {
			cold = time.Since(start)
		} else {
			warm += time.Since(start)
		}
	}
	b.ReportMetric(float64(cold.Microseconds())/1000, "ms/first")
	if b.N > 1 {
		b.ReportMetric(float64(warm.Microseconds())/1000/float64(b.N-1), "ms/reopen")
	}
}

// BenchmarkAnalysisNavigation follows the picker and times each selection
// through its first populated frame. Usage and Agents exclude the separate
// charge/budget ledger RPC so the timings isolate the analysis path.
func BenchmarkAnalysisNavigation(b *testing.B) {
	m, panel, remote := benchmarkAnalysisHistory(b)
	readAnalysis := analysisTestScreen(remote.ReadAnalysis)
	read := func(ctx context.Context, now time.Time, v viewer.PanelSnapshot, view viewer.AnalysisView) (analysis.Report, error) {
		view.Snapshot = true
		return m.readAnalysisScreen(ctx, readAnalysis, now, v.Rows, v.SubscriptionUsage, view)
	}
	l := makeLayout(132, 36)
	updates := make(chan analysisUpdate, 1)
	elapsed := make(map[string]time.Duration)
	for b.Loop() {
		p := openAnalysis(b.Context())
		u := UIState{analysis: p, Theme: Theme{Plain: true}}
		frame := renderAnalysisScreen(u, l, ViewChat)
		show := func(name, metric string, key Key) {
			start := time.Now()
			p.key(key, frame)
			p.request(read, nil, m.Snapshot(), panel.Snapshot(start), u.Theme, start, l.width, updates)
			if p.cancelRead != nil {
				p.accept(<-updates, time.Now(), l.width)
			}
			frame = renderAnalysisScreen(u, l, ViewChat)
			elapsed[metric] += time.Since(start)
			if p.problem != "" || p.rendered.view != name || p.rendered.raw != (key.Text == "e") || len(p.rows) == 0 || frame.SheetHeight == 0 {
				b.Fatalf("%s: no populated frame: %s", metric, p.problem)
			}
		}
		for i, name := range p.picker.Options {
			if name == "Export" {
				continue
			}
			for range i - p.picker.Selection {
				p.key(Key{Name: "down"}, frame)
			}
			show(name, strings.ReplaceAll(name, " ", ""), Key{Name: "enter"})
			if name == "Time" {
				show(name, "TimeRaw", Key{Text: "e"})
			}
			p.key(Key{Name: "escape"}, frame)
		}
		p.key(Key{Name: "pageup"}, frame)
		show("Overview", "OverviewAgain", Key{Name: "enter"})
		p.cancel()
	}
	for name, total := range elapsed {
		b.ReportMetric(float64(total)/float64(time.Millisecond)/float64(b.N), "ms/"+name)
	}
}
