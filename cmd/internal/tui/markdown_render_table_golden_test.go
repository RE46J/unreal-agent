package tui

import (
	"fmt"
	"strings"
	"testing"
)

func TestMarkdownRenderTableGoldens(t *testing.T) {
	for _, viewport := range []struct {
		width int
		mode  string
		theme Theme
	}{
		{40, "color", Theme{Depth: ColorTrue}},
		{78, "color", Theme{Depth: ColorTrue}},
		{100, "color", Theme{Depth: ColorTrue}},
		{117, "color", Theme{Depth: ColorTrue}},
		{157, "color", Theme{Depth: ColorTrue}},
		{78, "NO_COLOR", Theme{Depth: ColorTrue, NoColor: true}},
		{78, "Plain", Theme{Plain: true}},
		{78, "ASCII", Theme{ASCII: true}},
	} {
		for _, sample := range []struct {
			name, source string
			want         func(int, Theme) []string
		}{
			{"example", markdownRenderExampleTable, markdownGoldenExampleTable},
			{"benchmark", markdownRenderBenchmarkTable, markdownGoldenBenchmarkTable},
		} {
			t.Run(fmt.Sprintf("%s/%d/%s", sample.name, viewport.width, viewport.mode), func(t *testing.T) {
				checkMarkdownRenderRows(t, sample.source, viewport.width, viewport.theme, sample.want(viewport.width, viewport.theme), -1, "")
			})
		}
	}
}

func markdownGoldenTableRail(t Theme) string {
	if t.ASCII {
		return markdownGoldenSGR("2", " | ")
	}
	return markdownGoldenSGR("2", " │ ")
}

func markdownGoldenTableRule(t Theme, rule string) string {
	if t.ASCII {
		rule = strings.NewReplacer("─", "-", "┼", "+").Replace(rule)
	}
	return markdownGoldenSGR("2", rule)
}

func markdownGoldenExampleTable(width int, theme Theme) []string {
	if theme.Plain {
		want := []string{"| 項目 | 説明 | 状態 |", "|:---|:---:|---:|"}
		const description = "| 描画 | 全角の文字を含む長めの説明文で、列が収まらない場合を確かめるための行"
		if width == 78 {
			want = append(want, description, "| 済み |")
		} else {
			want = append(want, description+" | 済み |")
		}
		return append(want, "| copy | 元の Markdown | 未 |")
	}

	sgr, rail := markdownGoldenSGR, markdownGoldenTableRail(theme)
	left, middle, right := sgr("1", "項目"), sgr("1", "説明"), sgr("1", "状態")
	spaces := func(n int) string { return strings.Repeat(" ", n) }
	switch width {
	case 40:
		rule := markdownGoldenTableRule(theme, "─────┼────────────────────────────┼─────")
		return []string{
			left + rail + spaces(11) + middle + spaces(11) + rail + right,
			rule,
			"描画" + rail + "全角の文字を含む長めの説明" + rail + "済み",
			"    " + rail + "文で、列が収まらない場合を" + rail + "    ",
			"    " + rail + "     確かめるための行     " + rail + "    ",
			rule,
			"copy" + rail + "      元の Markdown       " + rail + "  未",
		}
	case 78:
		rule := markdownGoldenTableRule(theme, "─────┼──────────────────────────────────────────────────────────────────┼─────")
		return []string{
			left + rail + spaces(30) + middle + spaces(30) + rail + right,
			rule,
			"描画" + rail + "全角の文字を含む長めの説明文で、列が収まらない場合を確かめるため" + rail + "済み",
			"    " + rail + spaces(30) + "の行" + spaces(30) + rail + "    ",
			rule,
			"copy" + rail + spaces(25) + "元の Markdown" + spaces(26) + rail + "  未",
		}
	default: // Natural 82-cell table at widths 100, 117 and 157.
		return []string{
			left + rail + spaces(32) + middle + spaces(32) + rail + right,
			markdownGoldenTableRule(theme, "─────┼──────────────────────────────────────────────────────────────────────┼─────"),
			"描画" + rail + "全角の文字を含む長めの説明文で、列が収まらない場合を確かめるための行" + rail + "済み",
			"copy" + rail + spaces(27) + "元の Markdown" + spaces(28) + rail + "  未",
		}
	}
}

func markdownGoldenBenchmarkTable(width int, theme Theme) []string {
	if theme.Plain {
		// At 78 cells, the second data line wraps before the 33695/... word.
		return []string{
			"| Benchmark | 1 | 2 | 3 | 4 | 5 | 6 |",
			"| :--- | :--- | :--- | :--- | :--- | :--- | :--- |",
			"| RenderFrameLargeSession | 7742/13427/37 | 10278/14252/39 | 11929/14572/40 |",
			"10766/14499/39 | 11921/14837/40 | 8939/13846/38 |",
			"| RenderFrameLargeSessionKeyInput | 34891/70098/192 | 33831/70118/192 |",
			"33695/70066/192 | 29831/70157/192 | 32364/70081/192 | 33355/70072/192 |",
		}
	}

	rail := markdownGoldenTableRail(theme)
	bold := func(s string) string { return markdownGoldenSGR("1", s) }
	row := func(cells ...string) string { return strings.Join(cells, rail) }
	switch width {
	case 40:
		rule := markdownGoldenTableRule(theme, "──────────┼─────────────────────────────")
		return []string{
			row(bold("Benchmark"), "RenderFrameLargeSession"),
			row(bold("1")+"        ", "7742/13427/37"),
			row(bold("2")+"        ", "10278/14252/39"),
			row(bold("3")+"        ", "11929/14572/40"),
			row(bold("4")+"        ", "10766/14499/39"),
			row(bold("5")+"        ", "11921/14837/40"),
			row(bold("6")+"        ", "8939/13846/38"),
			rule,
			row(bold("Benchmark"), "RenderFrameLargeSessionKeyIn"),
			row("         ", "put"),
			row(bold("1")+"        ", "34891/70098/192"),
			row(bold("2")+"        ", "33831/70118/192"),
			row(bold("3")+"        ", "33695/70066/192"),
			row(bold("4")+"        ", "29831/70157/192"),
			row(bold("5")+"        ", "32364/70081/192"),
			row(bold("6")+"        ", "33355/70072/192"),
		}
	case 78, 100, 117:
		// The benchmark name needs 16 cells after the word-width cap, and
		// each slash-separated measurement in the second record needs 15.
		// With the rails, the horizontal table needs at least 124 cells.
		rule := markdownGoldenTableRule(theme, "──────────┼"+strings.Repeat("─", width-11))
		return []string{
			row(bold("Benchmark"), "RenderFrameLargeSession"),
			row(bold("1")+"        ", "7742/13427/37"),
			row(bold("2")+"        ", "10278/14252/39"),
			row(bold("3")+"        ", "11929/14572/40"),
			row(bold("4")+"        ", "10766/14499/39"),
			row(bold("5")+"        ", "11921/14837/40"),
			row(bold("6")+"        ", "8939/13846/38"),
			rule,
			row(bold("Benchmark"), "RenderFrameLargeSessionKeyInput"),
			row(bold("1")+"        ", "34891/70098/192"),
			row(bold("2")+"        ", "33831/70118/192"),
			row(bold("3")+"        ", "33695/70066/192"),
			row(bold("4")+"        ", "29831/70157/192"),
			row(bold("5")+"        ", "32364/70081/192"),
			row(bold("6")+"        ", "33355/70072/192"),
		}
	case 157:
		rule := markdownGoldenTableRule(theme, "────────────────────────────────┼─────────────────┼─────────────────┼─────────────────┼─────────────────┼─────────────────┼────────────────")
		return []string{
			row(bold("Benchmark")+"                      ", bold("1")+"              ", bold("2")+"              ", bold("3")+"              ", bold("4")+"              ", bold("5")+"              ", bold("6")),
			rule,
			row("RenderFrameLargeSession        ", "7742/13427/37  ", "10278/14252/39 ", "11929/14572/40 ", "10766/14499/39 ", "11921/14837/40 ", "8939/13846/38"),
			row("RenderFrameLargeSessionKeyInput", "34891/70098/192", "33831/70118/192", "33695/70066/192", "29831/70157/192", "32364/70081/192", "33355/70072/192"),
		}
	}
	panic("no benchmark table golden for this width")
}
