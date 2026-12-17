package tui

import (
	"slices"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/orchestration"
)

func TestPurposeLimitsPanel(t *testing.T) {
	e := newEditorFixture(t)
	e.draft.Purposes = append(e.draft.Purposes,
		orchestration.Purpose{ID: "verify", Name: "検証", Role: "lead"},
		orchestration.Purpose{ID: "off", Name: "停止", Role: "lead", Disabled: true},
	)
	key := func(k string) { e.key(Key{Name: k}, 20) }
	text := func(s string) { e.key(Key{Text: s}, 20) }
	key("down")
	text("l")
	if e.page != "limits" || len(e.picker.Options) != 4 || !strings.Contains(e.picker.Options[2], "メイン統括") || !strings.Contains(e.picker.Options[3], "検証") {
		t.Fatalf("parent list %q", e.picker.Options)
	}
	key("enter")
	text("8")
	key("enter")
	key("down")
	key("enter")
	text("-1")
	key("enter")
	if e.message == "" || e.field == "" || e.role().MaxPerParent != 0 {
		t.Fatal("invalid input changed parent limit")
	}
	key("escape")
	key("enter")
	text("2")
	key("enter")
	key("down")
	key("space")
	key("down")
	key("enter")
	if !slices.Equal(e.role().Parents, []string{"main", "verify"}) {
		t.Fatal(e.role().Parents)
	}
	key("up")
	key("space")
	key("escape")
	if e.page != "roles" || e.role().MaxActive != 8 || e.role().MaxPerParent != 2 || !slices.Equal(e.role().Parents, []string{"verify"}) {
		t.Fatal(e.page, e.role())
	}
	if err := e.draft.Validate(); err != nil {
		t.Fatal(err)
	}
	e.draft.Purposes[2].Name = "検証統括"
	if label := purposeLimitsLabel(e.draft, *e.role()); label != "全体 8　親別 2　親 検証統括" {
		t.Fatal(label)
	}
	text("l")
	key("enter")
	text("0")
	key("enter")
	key("end")
	key("space")
	if e.role().MaxActive != 0 || len(e.role().Parents) > 0 || !strings.Contains(e.picker.Options[0], "既定") {
		t.Fatal(e.role())
	}
	key("escape")
	key("down")
	text("l")
	if len(e.picker.Options) != 3 || !strings.Contains(e.picker.Options[2], "メイン統括") {
		t.Fatalf("lead parent list %q", e.picker.Options)
	}
}
