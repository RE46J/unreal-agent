package tui

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestMarkdownDraftMatchesCanonical(t *testing.T) {
	t.Parallel()
	const openFence = "```go\n    return 12345678901234567890"
	const tableHeader = "| **A** | B |"
	const table = tableHeader + "\n| --- | --- |\n| x | 木木 |"
	for _, tc := range []struct {
		name, text, first string
		theme             Theme
		width             int
		last, seam        string
		linked            bool
	}{
		{name: "open fence", text: openFence, first: "go", width: 16, seam: "↪"},
		{name: "closed fence", text: openFence + "\n```", first: "go", width: 16, seam: "↪"},
		{name: "NO_COLOR open fence", text: openFence, first: "```go", theme: Theme{NoColor: true}, width: 16, seam: "↪"},
		{name: "Plain ASCII fence", text: openFence + "\n", first: "```go", theme: Theme{Plain: true, ASCII: true}, width: 16, seam: ">"},
		{name: "unfinished emphasis", text: "**pending", first: "**pending", width: 16},
		{name: "closed emphasis with blank lines", text: "**done**\n\n\nend\n\n", first: "done", last: "", width: 16},
		{name: "table header as prose", text: tableHeader, first: "| A | B |", width: 13},
		{name: "table promoted by delimiter", text: tableHeader + "\n| --- | --- |", first: "A │ B", width: 13},
		{name: "regular table", text: table, first: "A │ B", width: 13},
		{name: "table becomes vertical as row grows", text: table + "\n| " + strings.Repeat("猫", 13) + " | 値 |", first: "A │ x", width: 13},
		{name: "linked draft", text: "[docs](https://example.com)", first: "docs (https://example.com)", theme: Theme{Hyperlinks: true}, width: 40, linked: true},
		{name: "sanitized draft", text: "[docs](https://exa\u202emple.com\x1b]8;;https://evil.invalid\a)", first: "docs (https://example.com)", theme: Theme{Hyperlinks: true}, width: 40},
		{name: "clipped draft", text: "intro\n" + strings.Repeat("x", messageDisplayBytes), first: "intro", last: clippedMessage, width: 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewModel("s")
			m.setProgress(&host.Progress{Mode: "streaming", Text: tc.text})
			s, u, l := idleSnapshot(), UIState{Theme: tc.theme}, layout{text: tc.width}
			s.Progress, s.progressUnsafeLinks = m.state.Progress, m.state.progressUnsafeLinks
			draft := conversation(s, u, l)
			s.Progress = nil
			s.Entries = entriesFor(host.HistoryItem{Sequence: 1, Kind: sessionstore.ItemModelResponse, Data: sessionstore.ModelResponse{Response: llm.Response{Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: tc.text}}}}}})
			canonical := conversation(s, u, l)
			if len(draft) == 0 || len(draft) != len(canonical) {
				t.Fatalf("draft has %d rows, canonical has %d rows", len(draft), len(canonical))
			}
			if got := draft[0].content.plain(); got != tc.first {
				t.Errorf("first draft row: got %q, want %q", got, tc.first)
			}
			if strings.HasSuffix(tc.text, "\n") || tc.last != "" {
				if got := draft[len(draft)-1].content.plain(); got != tc.last {
					t.Errorf("last draft row: got %q, want %q", got, tc.last)
				}
			}
			if got := strings.Contains(draft[0].content.paint(tc.theme), "\x1b]8;;https://"); got != tc.linked {
				t.Errorf("draft hyperlink enabled = %v, want %v", got, tc.linked)
			}
			wrapped := false
			for i, row := range draft {
				if !reflect.DeepEqual(row.content, canonical[i].content) {
					t.Fatalf("row %d: draft %q != canonical %q", i, row.content.paint(tc.theme), canonical[i].content.paint(tc.theme))
				}
				mark := tc.theme.symbol("⋮", ":")
				if tc.seam != "" && canonical[i].seam == tc.seam {
					mark, wrapped = tc.seam, true
				}
				if row.role != "draft" || row.seam != mark {
					t.Errorf("row %d identity: role %q, seam %q; want draft and %q", i, row.role, row.seam, mark)
				}
			}
			if tc.seam != "" && !wrapped {
				t.Errorf("draft did not hard-wrap the fence with %q", tc.seam)
			}
		})
	}
}

func TestMarkdownDraftCacheReusesOnlyCurrentLayout(t *testing.T) {
	t.Parallel()
	s, u := idleSnapshot(), UIState{View: ViewChat, Now: time.Unix(100, 0), cache: &bodyCache{}}
	s.Version, u.Viewer.Version = 1, 1
	s.Progress = &host.Progress{Mode: "streaming", Text: "**draft** `go` [docs](https://example.com)"}
	width, height := 80, 24
	cachedFrameOracle(t, s, u, width, height)
	c := u.cache
	first := &c.draft.rows[0]
	u.Now = u.Now.Add(time.Second)
	cachedFrameOracle(t, s, u, width, height)
	if &c.draft.rows[0] != first {
		t.Fatal("clock rebuilt draft layout")
	}
	for _, step := range []func(){
		func() { width = 60 },
		func() { u.Theme.NoColor = true },
		func() { u.Theme.Plain = true },
		func() { u.Theme.ASCII = true },
		func() { width = 80; u.Theme = Theme{} },
		func() { s.progressUnsafeLinks = true; s.Version++ },
		func() { s.Progress.Truncated = true; s.Version++ },
		func() { s.Progress.Text += " **updated**"; s.Version++ },
	} {
		prev := &c.draft.rows[0]
		step()
		cachedFrameOracle(t, s, u, width, height)
		if len(c.draft.rows) == 0 || &c.draft.rows[0] == prev || &c.draft.rows[0] == first {
			t.Fatalf("draft reused stale layout for %+v", c.draft.key)
		}
	}
	s.Progress = nil
	s.Version++
	cachedFrameOracle(t, s, u, width, height)
	if c.draft.key != (draftKey{}) || len(c.draft.rows) != 0 || len(c.entries) != 0 {
		t.Fatal("obsolete draft was retained")
	}
}
