package tui

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

const childPreviewRaw = "# **bold** `code` \\* [t](u)"
const childPreviewStyled = "bold code * t"

func TestChildFocusMarkdownOnlyForModelFields(t *testing.T) {
	s, u := idleSnapshot(), childUI(2)
	r := u.Viewer.Rows[1]
	r.Label, r.Generation = childPreviewRaw, "observed"
	r.Activity, r.ActivityIsModel = childPreviewRaw, true
	r.Usage = viewer.Usage{Known: true, Input: 10, Output: 2}
	r.Operations = []viewer.OperationRow{{Tool: childPreviewRaw, Status: operation.StatusCompleted}}
	r.Finish = &viewer.Finish{
		Status: "success", Summary: "先に  確認\n" + childPreviewRaw,
		ChangedFiles: []string{"a", "b"}, Tests: []string{"focused"},
		Blockers: []string{childPreviewRaw, "表示しない"},
	}
	for _, theme := range []Theme{{}, {NoColor: true, ASCII: true}, {Plain: true}} {
		u.Theme = theme
		rows := focusRows(r, children(u, s), s, u, makeLayout(110, 30))
		want := childPreviewStyled
		if theme.Plain {
			want = childPreviewRaw
		}
		for _, text := range []string{
			"[A] " + childPreviewRaw,
			"活動  " + want,
			"操作  " + theme.symbol("✓", "+") + " " + childPreviewRaw + " 1",
			"使用量  ", "キャッシュ  ",
			"終了報告  完了: 先に  確認 " + want + "  変更2件, テスト1件, 支障2件",
			"支障  " + want,
		} {
			if !strings.Contains(plainRows(rows), text) {
				t.Fatalf("theme %+v: missing %q in:\n%s", theme, text, plainRows(rows))
			}
		}
		if strings.Contains(plainRows(rows), "表示しない") {
			t.Fatal("displayed more than the first blocker")
		}
	}
	u.Theme = Theme{}
	r.Activity, r.ActivityIsModel = "input: "+childPreviewRaw, false
	if got := plainRows(focusRows(r, children(u, s), s, u, makeLayout(110, 30))); !strings.Contains(got, "活動  input: "+childPreviewRaw) {
		t.Fatalf("non-model activity was changed: %s", got)
	}
	// The raw full report used to be protected, even when the sensitive part
	// is in an omitted link destination or beyond the width of the row.
	r.Finish.Summary = "# **summary** [visible](https://example.invalid/?email=placeholder)"
	r.Finish.Blockers = []string{"# **blocker** [visible](https://example.invalid/?email=placeholder)"}
	got := plainRows(focusRows(r, children(u, s), s, u, makeLayout(25, 30)))
	if !strings.Contains(got, "終了報告  [protected]") || !strings.Contains(got, "支障  [protected]") || strings.Contains(got, "visible") {
		t.Fatalf("raw Finish protection lost: %s", got)
	}
}

func TestChildFocusMarkdownKeepsGraphemeAndEllipsisAtWidth(t *testing.T) {
	s, u := idleSnapshot(), childUI(1)
	r := u.Viewer.Rows[1]
	r.Generation, r.Activity, r.ActivityIsModel = "observed", "# **界界**", true
	l := makeLayout(12, 30)
	for _, theme := range []Theme{{}, {NoColor: true, ASCII: true}} {
		u.Theme = theme
		got := focusRows(r, children(u, s), s, u, l)[1]
		want := "  活動  界" + theme.symbol("…", "~")
		if got.plain() != want || got.width() != l.main {
			t.Fatalf("theme %+v: row %q (%d), want %q (%d)", theme, got.plain(), got.width(), want, l.main)
		}
	}
}

func TestChildHistoryMarkdownOnlyForModelText(t *testing.T) {
	s, u := idleSnapshot(), childUI(1)
	r := u.Viewer.Rows[1]
	u.Viewer.Selected = r.ID
	page := &host.HistoryPage{}
	u.Viewer.Transcript = page
	add := func(kind sessionstore.ItemKind, data any) {
		page.Items = append(page.Items, host.HistoryItem{Sequence: sessionstore.Sequence(len(page.Items) + 1), Kind: kind, Data: data})
	}
	asJSON := func(value any) jsontext.Value {
		t.Helper()
		payload, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return payload
	}
	const multiline = childPreviewRaw + "\n\n## **next**"
	const folded = childPreviewRaw + " ## **next**"
	add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{Response: llm.Response{
		Output: []llm.Item{
			{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: multiline}},
			{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "read", Name: "read", Arguments: string(asJSON(map[string]string{"path": childPreviewRaw}))}},
		},
		Failure: &llm.Failure{Code: "fixture", Message: multiline},
	}})
	add(sessionstore.ItemInput, inbox.Input{ID: "user-text", Kind: inbox.InputExternal, Payload: asJSON(multiline)})
	add(sessionstore.ItemInput, inbox.Input{ID: "stop", Kind: inbox.InputControl, Payload: asJSON(inbox.ControlMessage{Mode: inbox.StopHard})})
	add(sessionstore.ItemInput, inbox.Input{ID: "crash", Kind: inbox.InputCrash})
	peer := func(id, kind string, sender session.ID, handle operation.ID) {
		add(sessionstore.ItemInput, inbox.Input{ID: inbox.ID(id), Kind: inbox.InputPeer, Payload: asJSON(inbox.PeerMessage{
			Version: 1, Sender: string(sender), Target: string(r.ID), Handle: string(handle), Kind: kind, Text: multiline,
		})})
	}
	const handle = operation.ID("grandchild")
	worker := identity.ChildID(r.ID, handle)
	peer("send:model-message", "message", worker, handle)
	peer("send:model-progress", "progress", worker, handle)
	peer("send:parent", "message", r.ParentID, r.ParentOperationID)
	peer("task:start", "message", r.ParentID, r.ParentOperationID)
	peer("approval:notice", "message", worker, handle)
	peer("usage-wait:notice", "progress", worker, handle)
	peer("ready:notice", "ready", worker, handle)
	peer("ended:notice", "ended", worker, handle)

	for _, theme := range []Theme{{}, {NoColor: true, ASCII: true}, {Plain: true}} {
		u.Theme = theme
		rows := focusRows(r, children(u, s), s, u, makeLayout(110, 30))
		want := childPreviewStyled + " next"
		if theme.Plain {
			want = folded
		}
		for _, line := range []string{
			"1  応答  " + want,
			"操作  read " + childPreviewRaw,
			"1  エラー  " + folded,
			"2  あなた  " + folded,
			"3  制御  停止要求",
			"4  制御  crash recorded",
			"5  子  " + want,
			"6  子  " + want,
		} {
			if !strings.Contains(plainRows(rows), line) {
				t.Fatalf("theme %+v: missing %q in:\n%s", theme, line, plainRows(rows))
			}
		}
		for seq := 7; seq <= 12; seq++ {
			if line := fmt.Sprintf("\n  %d  子  %s", seq, folded); !strings.Contains(plainRows(rows), line) {
				t.Fatalf("theme %+v: changed non-model peer at %d:\n%s", theme, seq, plainRows(rows))
			}
		}
	}
}
