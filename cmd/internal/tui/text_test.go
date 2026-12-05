package tui

import (
	"slices"
	"strings"
	"testing"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/terminaltext"
)

func TestAppendCleanGlyphsMatchesGraphemes(t *testing.T) {
	link, ok := terminaltext.ParseURL("https://example.com/note")
	if !ok {
		t.Fatal("invalid test link")
	}
	for _, text := range []string{"", "plain\tASCII", "A日👩🏽‍💻e\u0301\t✈\ufe0e✈\ufe0f🇯🇵🇺🇸🇦"} {
		prefix := line{{text: "x", width: 1, style: meta}}
		got := appendCleanGlyphs(slices.Clone(prefix), text, strong, link)
		want := prefix
		g := uniseg.NewGraphemes(strings.ReplaceAll(text, "\t", "    "))
		for g.Next() {
			want = append(want, glyph{text: g.Str(), width: g.Width(), style: strong, link: link})
		}
		if !slices.Equal(got, want) {
			t.Fatalf("appendCleanGlyphs(%q) = %+v, want %+v", text, got, want)
		}
	}
}

func TestAppendCleanGlyphsDoesNotReservePerCombiningRune(t *testing.T) {
	text := "e" + strings.Repeat("\u0301", 4096)
	got := appendCleanGlyphs(nil, text, normal, terminaltext.URL{})
	if len(got) != 1 || got[0].text != text || got[0].width != 1 {
		t.Fatalf("combining sequence: len=%d, want one intact width-one glyph", len(got))
	}
	if cap(got) >= 4096 {
		t.Fatalf("reserved %d glyphs for one cluster", cap(got))
	}
}

func TestTailTruncatesAtGraphemeCellBoundaries(t *testing.T) {
	for _, tc := range []struct {
		text  string
		width int
		want  string
	}{
		{"abcdef", 4, "abc…"},
		{"abcdef", 6, "abcdef"},
		{"abcdef", 1, "…"},
		{"abcdef", 0, ""},
		{"abcdef", -1, ""},
		{"", 1, ""},
		{"日本語の題名", 7, "日本語…"},
		{"日本語の題名", 6, "日本…"},
		{"日本", 1, "…"},
		{"e\u0301clair", 3, "e\u0301c…"},
		{"👩🏽‍💻abcd", 3, "👩🏽‍💻…"},
		{"👩🏽‍💻abcd", 2, "…"},
		{"🇯🇵abcd", 3, "🇯🇵…"},
		{"a\nbcdef", 5, "a bc…"},
		{"\x1b[31mabcdef\x1b[0m", 4, "abc…"},
	} {
		for _, theme := range []Theme{{}, {ASCII: true}} {
			want := tc.want
			if theme.ASCII && strings.HasSuffix(want, "…") {
				want = want[:len(want)-len("…")] + "~"
			}
			got := tail(tc.text, tc.width, theme)
			if got != want || uniseg.StringWidth(got) > max(0, tc.width) {
				t.Fatalf("tail(%q, %d, %+v) = %q, want %q", tc.text, tc.width, theme, got, want)
			}
		}
	}
	if got := middle("prefix/suffix", 9, Theme{}); got != "pref…ffix" {
		t.Fatalf("path/ID middle truncation changed: %q", got)
	}
}

func TestWrapLineLatinRunBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		width      int
		want       []string
	}{
		{"stop at CJK", "start 日本語abcdef", 14, []string{"start 日本語", "abcdef"}},
		{"split run at row start", "abcdefghij", 4, []string{"abcd", "efgh", "ij"}},
		{"keep English words", "short words stay whole", 12, []string{"short words", "stay whole"}},
		{"no closing punctuation at row start", "猫猫猫。犬", 6, []string{"猫猫", "猫。犬"}},
		{"no opening punctuation at row end", "最初 は「alpha」続く", 12, []string{"最初 は", "「alpha」続", "く"}},
		{"closing punctuation then Latin run then opening punctuation", "猫「abc」", 7, []string{"猫", "「abc」"}},
		{"width fallback when no legal break fits", "123］", 3, []string{"123", "］"}},
		{"width fallback when earlier break leaves only spaces", "  abc", 4, []string{"  ab", "c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, row := range wrapLine(textLine(tc.text, normal), tc.width, false, 0) {
				got = append(got, row.plain())
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWrapLineStage3ReportBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		width      int
		want       []string
	}{
		// The Clock row in stage3/report.md:109.
		{"comma separated number", "Clock 2,433,487", 13, []string{"Clock", "2,433,487"}},
		// The range from stage3/sample4-chat-04.txt:13–14, with bracket variants.
		{"square brackets", "7,468［7,286–7,570］", 7, []string{"7,468", "［7,286", "–", "7,570］"}},
		{"tortoise shell brackets", "7,468〔7,286–7,570〕", 7, []string{"7,468", "〔7,286", "–", "7,570〕"}},
		{"braces", "7,468｛7,286–7,570｝", 7, []string{"7,468", "｛7,286", "–", "7,570｝"}},
		// The cell widths in stage4/wrap-02-table-120-chat.txt:13–14.
		{"table range width 18", "7,468［7,286–7,570］", 18, []string{"7,468［7,286–", "7,570］"}},
		{"table range width 21", "13,090［13,065–13,104］", 21, []string{"13,090［13,065–", "13,104］"}},
		// The end of the paragraph from stage3/sample3-split-01.txt:8–9, with punctuation variants.
		{"middle dot", "push・merge・PR なし", 11, []string{"push・", "merge・PR", "なし"}},
		{"fullwidth colon", "push・merge：PR なし", 11, []string{"push・", "merge：PR", "なし"}},
		{"fullwidth semicolon", "push・merge；PR なし", 11, []string{"push・", "merge；PR", "なし"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, row := range wrapLine(textLine(tc.text, normal), tc.width, false, 0) {
				got = append(got, row.plain())
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWrapLineStage2SplitReport(t *testing.T) {
	// The original paragraphs from stage1/report.md:3,50, as drawn in the
	// 78-cell Split body in stage2/sample3-split-{01,05}.txt.
	const width = 78
	for _, tc := range []struct {
		name, markdown string
		want           []string
	}{
		{
			name: "benchmark summary",
			markdown: "**完了・確認済み。** `/home/me/src/ua-md` の `feat/markdown-rendering` に " +
				"`a480095d0912b59fd2486e3f334d4a2f205af886` をローカル commit。設計の6例、最終版 fuzz（4,815,767回）、" +
				"対象の race、`make prepush` が成功。見本の解析中央値は **3,714 ns/op**、goldmark GFM の **0.469倍**（2倍以内を達成）。" +
				"現在の描画は無変更。push・merge・PR なし。作業ツリーは clean。",
			want: []string{
				"完了・確認済み。 /home/me/src/ua-md の feat/markdown-rendering に",
				"a480095d0912b59fd2486e3f334d4a2f205af886 をローカル commit。設計の6例、最終版",
				"fuzz（4,815,767回）、対象の race、make prepush が成功。見本の解析中央値は",
				"3,714 ns/op、goldmark GFM の 0.469倍（2倍以内を達成）。現在の描画は無変更。",
				"push・merge・PR なし。作業ツリーは clean。",
			},
		},
		{
			name:     "emphasis comparison",
			markdown: "太字は `<strong>` を数えた。自前側は `InlineStrong` の節を比較（`TestMarkdownInlineCJKEmphasis` の最終版は6例すべて成功）。",
			want: []string{
				"太字は <strong> を数えた。自前側は InlineStrong の節を比較",
				"（TestMarkdownInlineCJKEmphasis の最終版は6例すべて成功）。",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, row := range entryBody(Entry{Role: "agent", Text: tc.markdown}, width, Theme{}) {
				got = append(got, row.text.plain())
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
