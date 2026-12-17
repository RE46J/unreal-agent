//go:build linux || darwin

package tui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"github.com/unreallabsai/unreal-agent/internal/testsession"
)

func TestAnalyzeTreeGatewayPreservesViewsAndExport(t *testing.T) {
	// The screen goldens include local clock labels. Start under UTC without
	// mutating time.Local while the Host or HTTP goroutines can read it.
	const marker = "UNREAL_TEST_ANALYSIS_GATEWAY_UTC"
	if os.Getenv(marker) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAnalyzeTreeGatewayPreservesViewsAndExport$")
		cmd.Env = append(os.Environ(), "TZ=UTC", marker+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("analysis screens under UTC: %v\n%s", err, out)
		}
		return
	}
	ctx, dir := t.Context(), t.TempDir()
	fixture := testsession.WriteWorkerTierTree(t, dir)
	store, err := localfile.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	const question = "【要確認】先にどの試験を行いますか？"
	q, err := contextstate.NewEvent("fixture-question", contextstate.QuestionChanged, contextstate.Question{
		ID: "fixture-question", FirstLine: question, Status: contextstate.QuestionOpen,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitStart := fixture.At.Add(3 * time.Minute)
	now := waitStart.Add(time.Minute)
	retry := now.Add(time.Hour)
	pending := permission.Pending{ID: "fixture-pending", Tool: "Bash"}
	appendAnalysisGatewayItem(t, dir, "main", 9, waitStart.Add(-time.Second), sessionstore.ItemContextEvent, q)
	appendAnalysisGatewayItem(t, dir, "main", 10, waitStart, sessionstore.ItemHostRecord, sessionstore.HostRecord{
		Version: 1, Kind: sessionstore.HostApproval, Approval: &permission.Approval{Request: pending},
	})
	appendAnalysisGatewayItem(t, dir, "main", 11, waitStart.Add(time.Second), sessionstore.ItemHostRecord, sessionstore.HostRecord{
		Version: 1, Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{Kind: "usage_limit_wait", StartedAt: waitStart, RetryAt: retry},
	})
	child := fixture.Workers["qwen-archived"]
	appendAnalysisGatewayItem(t, dir, child, 5, waitStart, sessionstore.ItemHostRecord, sessionstore.HostRecord{
		Version: 1, Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{
			Kind: llm.ActivitySubscriptionUsage, Provider: "claude",
			Subscription: []llm.SubscriptionUsage{{Window: "seven_day", UsedPercent: new(67.0), ResetsAt: retry}},
		},
	})
	if moved, err := store.ArchiveChild(ctx, localfile.ArchiveEntry{ChildID: child, ParentID: fixture.Lead, OperationID: "qwen-archived", Status: operation.StatusCompleted}); err != nil || !moved {
		t.Fatal(moved, err)
	}
	// Keep Host startup and background writes off the immutable analysis fixture.
	liveDir := t.TempDir()
	testsession.WriteWorkerTierTree(t, liveDir)
	h, err := host.New(ctx, host.Config{Directory: liveDir, Build: func(ctx context.Context, _ session.ID) (host.Runtime, error) {
		return host.Runtime{Builder: contextbuilder.NewBuilder(), LLM: archiveAnalysisModel{}, Tools: tool.NewRegistry(tool.StaticTranslators{}), Operations: operation.NewLocalOperationManager(ctx)}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	_, items, _, err := store.ReadSnapshot(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := h.Resume(ctx, host.Options{ID: "main", Configuration: items[0].Data.(sessionstore.HostRecord).Configuration})
	if err != nil {
		t.Fatal(err)
	}
	v, err := owner.InspectBefore(0, 1)
	if err != nil || !v.History.Older {
		t.Fatal("expected a lazy transcript", err)
	}
	m := NewModel(owner.ID)
	if err := m.seedTail(v); err != nil {
		t.Fatal(err)
	}
	// Add live evidence that the terminal, not the Host report, owns.
	m.setPermissions(v.Generation, permission.ModeSnapshot{Revision: v.Permissions.Revision + 1, Pending: []permission.Pending{pending}})
	if !m.progress(host.Event{Generation: v.Generation, Revision: v.Revision + 1, Progress: &host.Progress{Mode: "usage_limit_wait", RetryAt: retry}}) {
		t.Fatal("live retry was not applied")
	}
	m.setCapabilities(map[string]modelcatalog.Capabilities{"claude-code": {ToolBridge: "blocked_by_policy"}})
	m.state.ContextPackage = &contextengine.Diagnostics{CanonicalUnits: 10, Excluded: 2}
	ui := UIState{View: ViewChat, Now: now, Theme: Theme{Plain: true}}
	footer := func() string { return usagePanelText(m.Snapshot(), ui, makeLayout(160, 40)).plain() }
	if strings.Contains(footer(), "週 残り33%") {
		t.Fatal("fixture preloaded the archived child's allowance")
	}

	socketDir, err := os.MkdirTemp("/tmp", "ua-analyze-") // short enough for Unix sockets on Darwin
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(socketDir)
	socket := filepath.Join(socketDir, "host.sock")
	server, err := gateway.StartSessionCommands(ctx, socket, gateway.Config{Host: h, Extension: analysisTestExtension(h, dir)})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client := gateway.NewClient(socket)
	defer client.Close()
	screenCalls, exportCalls := 0, 0
	remote := viewer.Remote{ParentID: owner.ID, CallPages: func(ctx context.Context, raw jsontext.Value, consume func(jsontext.Value) error) error {
		var request struct{ Action string }
		if err := json.Unmarshal(raw, &request); err != nil {
			return err
		}
		switch request.Action {
		case "analyze_tree":
			screenCalls++
		case "analyze_export":
			exportCalls++
		}
		return client.ExtensionPages(ctx, raw, consume)
	}}
	// LastActivityAt participates in the projection, the large Label must not go over the wire.
	rows := []viewer.Row{{ID: fixture.Lead, Runtime: viewer.RuntimeRunning, LastActivityAt: now, Label: strings.Repeat("x", 128<<10)}}
	live := m.freezeAnalysisLive() // export is allowed even before the screen finishes
	// Ledger remains an independent read and is never exported. Verify every
	// selected sheet against the same old-reader glyphs at f13bc0c.
	for _, view := range analysis.Views[:len(analysis.Views)-1] {
		for _, raw := range []bool{false, true} {
			if raw && view != "Time" {
				continue
			}
			before := screenCalls
			sheet := viewer.AnalysisView{View: view, Raw: raw}
			got, err := m.readAnalysisScreen(ctx, analysisTestScreen(remote.ReadAnalysis), now, rows, nil, sheet)
			if err != nil || screenCalls != before+1 || exportCalls != 0 {
				t.Fatalf("%+v: expected one screen request and no detailed reads: %d %d %v", sheet, screenCalls-before, exportCalls, err)
			}
			if got.Tree == nil || got.Tree.Partial || got.Dashboard == nil {
				t.Fatal("subtree coverage lost", got.Tree, got.Dashboard)
			}
			if len(got.Tree.Sessions) != 0 || len(got.Tree.Tasks) != 0 || len(got.Context) != 0 || len(got.Activities) != 0 {
				t.Fatal("export-only detail was included in the screen response")
			}
			if (!raw || view != "Time") && len(got.Timeline) != 0 || view != "Turns" && len(got.Turns) != 0 ||
				(view != "Time" || raw) && len(got.Dashboard.Wall.Spans) != 0 ||
				view != "Usage" && view != "Agents" && view != "Overview" && len(got.Dashboard.Usage) != 0 ||
				view != "Context" && len(got.Dashboard.Context.Requests) != 0 {
				t.Fatalf("%+v: unrelated screen data was retained", sheet)
			}
			if view == "Agents" && (len(got.Dashboard.Children) != 7 || !slices.ContainsFunc(got.Dashboard.Children, func(c analysis.ChildSignal) bool {
				return c.ID == fixture.Lead && c.LastActivity.Equal(now)
			})) {
				t.Fatal("live child row was not composed with the report")
			}
			if view == "Time" && !raw {
				for _, kind := range []analysis.TimeKind{analysis.TimeLimit, analysis.TimeApproval} {
					if !slices.ContainsFunc(got.Dashboard.Wall.Spans, func(s analysis.TimeSpan) bool { return s.Kind == kind && s.Start.Equal(waitStart) && s.End.IsZero() }) {
						t.Fatalf("live span %d was lost across the gateway: %+v", kind, got.Dashboard.Wall.Spans)
					}
				}
			}
			if view == "Time" && raw && !strings.Contains(analysisText(got, view, 160, raw), question) {
				t.Fatal("private question is missing from the Time screen")
			}
			if view == "Usage" || view == "Agents" {
				got.Ledger = new(subagent.UsageReport)
			}
			for _, width := range []int{80, 160} {
				for _, ja := range []bool{false, true} {
					target := analysisTarget{view: view, width: width, raw: raw, ja: ja}
					want := analysisGatewayGoldenRows[target]
					if digest := analysisGatewayRowsDigest(analysisRows(got, target, ui.Theme)); digest != want {
						t.Fatalf("%+v rows changed over the gateway: sha256 %s, want %s\n%s", target, digest, want, analysisText(got, view, width, raw))
					}
				}
			}
		}
	}
	if !strings.Contains(footer(), "週 残り33%") {
		t.Fatal("archived child's observation did not reach /usage", footer())
	}
	beforeExport := screenCalls
	m.setCapabilities(nil) // changes after export selection cannot enter the file
	m.setPermissions(v.Generation, permission.ModeSnapshot{Revision: v.Permissions.Revision + 2})
	exported, err := live.readExport(ctx, analysisTestRemote(remote.ReadAnalysisExport), now, rows, nil)
	if err != nil || screenCalls != beforeExport || exportCalls != 1 {
		t.Fatal("expected a single additional export request", screenCalls, exportCalls, err)
	}
	if exported.Tree == nil || exported.Tree.Partial || len(exported.Tree.Sessions) != 8 || exported.Dashboard != nil {
		t.Fatal("export did not return just the complete public report", exported.Tree, exported.Dashboard)
	}
	for _, golden := range []struct{ format, digest string }{
		{"json", "6f5e74ba023608d42ddaac42fb6eebf57cb9d25ca7063ce6b4bd43c84936b08c"},
		{"markdown", "8402fcb1564f13751245658d76e4db2bf26adcf0e3584dcf0b6d4f4f92a16dfe"},
	} {
		got, err := analysis.Encode(exported, golden.format)
		if err != nil {
			t.Fatal(err)
		}
		if digest := fmt.Sprintf("%x", sha256.Sum256(got)); digest != golden.digest {
			t.Fatalf("public %s changed: %d bytes, sha256 %s, want %s", golden.format, len(got), digest, golden.digest)
		}
		for _, private := range []string{`"Dashboard":`, `"Ledger":`, `"Question":`, question} {
			if bytes.Contains(got, []byte(private)) {
				t.Fatalf("public %s exposes %q", golden.format, private)
			}
		}
	}
}

func appendAnalysisGatewayItem(t *testing.T, dir string, id session.ID, seq sessionstore.Sequence, at time.Time, kind sessionstore.ItemKind, data any) {
	t.Helper()
	line, err := json.Marshal(struct {
		Type string                           `json:"type"`
		Data struct{ Item sessionstore.Item } `json:"data"`
	}{"item", struct{ Item sessionstore.Item }{sessionstore.Item{Sequence: seq, RecordedAt: at, Kind: kind, Data: data}}})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, string(id)+".session.jsonl"), os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(append(line, '\n'))
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
}

func analysisGatewayRowsDigest(rows []line) string {
	var all strings.Builder
	for _, row := range rows {
		for _, g := range row {
			fmt.Fprintf(&all, "%q/%d/%+v/%s;", g.text, g.width, g.style, g.link.Open())
		}
		all.WriteByte('\n')
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(all.String())))
}

var analysisGatewayGoldenRows = map[analysisTarget]string{
	{view: "Layers", width: 160, ja: true}:                       "cced324f6ace4470d18c194862ce396933764f4c78ab77138fe98b1ba74fbbc8",
	{view: "Layers", width: 160}:                                 "eed491298bb12d1cb8a4b3bb28b088181bd5a2625bb9699e87df5b904ea489be",
	{view: "Layers", width: 80, ja: true}:                        "cced324f6ace4470d18c194862ce396933764f4c78ab77138fe98b1ba74fbbc8",
	{view: "Layers", width: 80}:                                  "eed491298bb12d1cb8a4b3bb28b088181bd5a2625bb9699e87df5b904ea489be",
	{view: "Overview", width: 80}:                                "99e7d82d8c90d310d5c1f729588814a55a11a09b09ec8c2b4dc0cad419d003e1",
	{view: "Overview", width: 80, ja: true}:                      "6cc2f7657a958678888ada94718d129a20978858eee1cfa79d4b54803e894bcc",
	{view: "Overview", width: 160}:                               "fb9a0520bd077d1768adbcd143eacabc0bd7fe8e3ad2a43059cd49ca98fa324c",
	{view: "Overview", width: 160, ja: true}:                     "d585e40b02a3c4207dc24a2ac73a32d6fe212cd02f3e532190fbd00e537958b3",
	{view: "Usage", width: 80}:                                   "6f90741c869dd9da0d00e259896ff8ac8705007b14b589b65c7a19c7bf58d366",
	{view: "Usage", width: 80, ja: true}:                         "f8d52fe640bdbf95f88da0fbd515d579b83f3850d1b86e594bd4fc350dff2f07",
	{view: "Usage", width: 160}:                                  "02e647abac65cac19f0bec033a64b57ff9d8c26717d52a62e21b3ac77b31baa3",
	{view: "Usage", width: 160, ja: true}:                        "f4c80952974ed9f82dd7010cc913afe98b5b76786728382af6875fb5ed3ccbac",
	{view: analysis.SubscriptionUsageView, width: 80}:            "29535dae4f06570b7232e269a56e699dfdfa9ac4eb3f0071d4e40ffd1b7dc72d",
	{view: analysis.SubscriptionUsageView, width: 80, ja: true}:  "9f9bafb4850afeb59d04d58d271d1a222e0c52a62da2b8bca8f832b45dfbe33c",
	{view: analysis.SubscriptionUsageView, width: 160}:           "d958900cb3d422092d938cdfcc587fc50fc10ed125391eb4bce0a38ff26dff5f",
	{view: analysis.SubscriptionUsageView, width: 160, ja: true}: "77a963a903394911134f4eb388351bf636c626e392f92ffb99bf1f1edd8bcec0",
	{view: "Context", width: 80}:                                 "370f78467c0a5d9795ea35107e011dba24ddac41e3534046879caca6032c56f1",
	{view: "Context", width: 80, ja: true}:                       "3c98aafaa4ed495649a601efddb90d08e64447badea1da3d3aa49879cae8ea6e",
	{view: "Context", width: 160}:                                "370f78467c0a5d9795ea35107e011dba24ddac41e3534046879caca6032c56f1",
	{view: "Context", width: 160, ja: true}:                      "3c98aafaa4ed495649a601efddb90d08e64447badea1da3d3aa49879cae8ea6e",
	{view: "Agents", width: 80}:                                  "5eb1aa1ff831eaa22a928c432073d9dfe516e3ccfd85f183e7a63410d61ed4e0",
	{view: "Agents", width: 80, ja: true}:                        "d63c0968dde89f8b887a854f0d7dfd5f9cf4673601d9c7c4523c2142cff4135b",
	{view: "Agents", width: 160}:                                 "7ea1b3408cf5d15e66a67c48246bfe6536a96165ecf71d86fac44fc6f9cfa152",
	{view: "Agents", width: 160, ja: true}:                       "bc52b97fa9ed246ac0e5fe8f2f5c66d987e5a7f1946b6640d1886ef1012572b4",
	{view: "Tools", width: 80}:                                   "d054963a84d7b19b6233adb79f34c7a79a292f81ce7479eb5f6ec2890f93fab0",
	{view: "Tools", width: 80, ja: true}:                         "794dc330ac4355839236381bfb66320f4c20b7a1979f4e39f6e07c53ea46569e",
	{view: "Tools", width: 160}:                                  "d054963a84d7b19b6233adb79f34c7a79a292f81ce7479eb5f6ec2890f93fab0",
	{view: "Tools", width: 160, ja: true}:                        "794dc330ac4355839236381bfb66320f4c20b7a1979f4e39f6e07c53ea46569e",
	{view: "Time", width: 80}:                                    "41b3b5cffd988521332b77c1e0a3be826afeb8ff40bbe52e0f749cd2389b77d7",
	{view: "Time", width: 80, ja: true}:                          "ee7df9190032d30641c3c7d7377bf9ce301a111780d67ccced676fc7011eb484",
	{view: "Time", width: 80, raw: true}:                         "08d0d353eca9471f408637d713b1c88f73d1cd56fbc251fc31c1ab64ceeaca14",
	{view: "Time", width: 80, raw: true, ja: true}:               "b76cb42789c3a164ea44b0d268b68f82a63ac023d77f4a3236ea510727c9c2d6",
	{view: "Time", width: 160}:                                   "92004d04053f796d5f5e8c15d3d91e818037a2faaf99f0bf6a0ef0523661dda7",
	{view: "Time", width: 160, ja: true}:                         "14f3fefe83c3537d094e35e1aeeefe9afd188ac431110af4cd207056a0dbcdad",
	{view: "Time", width: 160, raw: true}:                        "92a071adc4f665792a37b8a811b3cfc466d0d6c6971aa743dd62a3f8e14b4c73",
	{view: "Time", width: 160, raw: true, ja: true}:              "41ef2173f9a6ff5230ee3993c50961baf730f917d1f37fe7468e1691c3767f31",
	{view: "Errors", width: 80}:                                  "687f4184d02b6c928cb10cd08fc6f6f4fa63e10f97313b2d8f14f54c57ad1a41",
	{view: "Errors", width: 80, ja: true}:                        "7e3491423f27daca0caa5be8feb690ae16add4e7ce1139d43e5db887649ef5c0",
	{view: "Errors", width: 160}:                                 "0a00e223972e90e3ee708453fd371b10e7508e6e07624a8783aa668acacc2ede",
	{view: "Errors", width: 160, ja: true}:                       "4cd9b3a0c5931cc7d43eceaf20b13208748c7eac043a0df84fcfc65387872703",
	{view: "Turns", width: 80}:                                   "8235a1ea81cee5e05ee0884ebd8c480864315c3ee9802d8ca86c2f79a5936a23",
	{view: "Turns", width: 80, ja: true}:                         "b7b48eac058f143a8773339e6ef1adc7b342cf925136a704ce9863230aafc377",
	{view: "Turns", width: 160}:                                  "d47ca52f1b72553cf48a11d109b6d50f54fb321da7eba2b5677782d0366f88c2",
	{view: "Turns", width: 160, ja: true}:                        "76cc77c012c6b8a83f6e6caeb4c7e81e05cc303eb624fe805ac89430655edc44",
}
