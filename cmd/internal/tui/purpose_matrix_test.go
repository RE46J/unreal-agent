package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/cmd/internal/orchestration"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
)

func TestPurposeMatrixRankAndSource(t *testing.T) {
	e := newEditorFixture(t)
	e.role().Candidates = []orchestration.Choice{
		{Provider: "openai-codex", Model: "m0", Effort: "low", Fast: true},
		{Provider: "claude-code", Model: "m1", Effort: "high"},
		{Provider: "github-copilot", Model: "m2", Effort: "low"},
	}
	e.column = 1
	e.original.Inherited = map[string]orchestration.Choice{"worker": {Provider: "compat-team", Model: "local"}}
	e.redraw()
	ui := UIState{Picker: e.picker, Theme: Theme{Plain: true}, displayNames: map[string]string{"m0": "Astra", "m1": "Opus", "m2": "Carbon"}, displayRouteMarks: map[string]string{"github-copilot": "[GC]"}}
	show := func() string { return frameText(RenderFrame(Snapshot{}, ui, 141, 14)) }
	screen := show()
	for _, s := range []string{"第1候補", "第2候補", "第3候補", "第4候補", "Astra low Fast", "[Claude Opus high]", "[GC]Carbon low", "+ 追加", "継承 local", "claude-code / m1 high"} {
		if !strings.Contains(screen, s) {
			t.Fatalf("missing %q\n%s", s, screen)
		}
	}
	if strings.Index(screen, "Astra") > strings.Index(screen, "Opus") || strings.Index(screen, "Opus") > strings.Index(screen, "Carbon") {
		t.Fatal(screen)
	}
	if strings.Contains(screen, "自動切替を許可") {
		t.Fatal("permission shown before opt-in")
	}
	e.role().Candidates[1].AllowFallback = true
	e.redraw()
	if s := show(); !strings.Contains(s, "自動切替を許可") || !strings.Contains(s, "Opus high 自動]") {
		t.Fatal(s)
	}
	f := RenderFrame(Snapshot{}, ui, 60, 15)
	if s := frameText(f); !strings.Contains(s, "S 保存") || !strings.Contains(s, "? 操作") {
		t.Fatal(s)
	}
	e.pending["claude-code"] = true
	e.redraw()
	if s := show(); !strings.Contains(s, "取得中") {
		t.Fatal(s)
	}
	e.accept(purposeUpdate{provider: "claude-code", catalog: modelcatalog.Catalog{}})
	if s := show(); !strings.Contains(s, "利用不可") || !strings.Contains(s, "claude-code / m1 high") || e.column != 1 || len(e.role().Candidates) != 3 {
		t.Fatal(s)
	}
	e.column = 3
	e.redraw()
	if s := show(); !strings.Contains(s, "[+ 追加]") {
		t.Fatal(s)
	}
}

func TestPurposeMatrixViewportAndLabels(t *testing.T) {
	e := newEditorFixture(t)
	for i := range 20 {
		e.draft.Purposes = append(e.draft.Purposes, orchestration.Purpose{ID: fmt.Sprint(i), Name: fmt.Sprintf("担当%d", i), Role: "worker"})
	}
	e.index = len(e.draft.Purposes) - 1
	for i := range 13 {
		e.role().Candidates = append(e.role().Candidates, orchestration.Choice{Provider: "compat-team", Model: fmt.Sprintf("m-%d", i)})
	}
	e.column = 11
	e.redraw()
	ui := UIState{Picker: e.picker, Theme: Theme{Plain: true}, displayNames: map[string]string{"m-11": "\x1b[99mテスト\n🌱\u202e\t通知"}}
	for _, size := range [][2]int{{0, 0}, {2, 1}, {8, 2}, {30, 5}, {40, 8}, {80, 22}, {143, 32}} {
		f := RenderFrame(Snapshot{}, ui, size[0], size[1])
		if len(f.Lines) != size[1] {
			t.Fatal(f)
		}
		for _, row := range f.Lines {
			if strings.ContainsAny(row, "\n\r\t\x1b\u202e") || uniseg.StringWidth(row) > f.Width {
				t.Fatalf("%v %q", size, row)
			}
		}
		if size[0] >= 30 {
			s := frameText(f)
			for _, needle := range []string{"第12候補", "担当19", "m-11"} {
				if !strings.Contains(s, needle) {
					t.Fatalf("size %v missing %q\n%s", size, needle, s)
				}
			}
		}
	}
}

func TestPurposeMatrixDefaultAndDisabled(t *testing.T) {
	e := newEditorFixture(t)
	e.defaults = true
	e.draft.Purposes[1].Disabled = true
	e.redraw()
	ui := UIState{Picker: e.picker, Theme: Theme{Plain: true, ASCII: true}}
	s := frameText(RenderFrame(Snapshot{}, ui, 86, 12))
	for _, label := range []string{"今後の既定", "起動時に選択したモデルを維持", "停止", "レビュー", "継承"} {
		if !strings.Contains(s, label) {
			t.Fatalf("missing %q\n%s", label, s)
		}
	}
}
