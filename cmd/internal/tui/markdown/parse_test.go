package markdown

import (
	"reflect"
	"strings"
	"testing"
)

func TestMarkdownBlocks(t *testing.T) {
	t.Run("physical lines and blank lines", func(t *testing.T) {
		blocks := Parse("一行目 *未閉じ\n二行目*\n\n \t\n前書き\n---\n# 見出し ###\n###### 補足\n####### 範囲外\n  最後\n")
		checkBlockKinds(t, blocks, BlockParagraph, BlockBlank, BlockBlank, BlockParagraph, BlockRule, BlockHeading, BlockHeading, BlockParagraph, BlockBlank)
		checkLiteralLines(t, blocks[0], "一行目 *未閉じ", "二行目*")
		checkLiteralLines(t, blocks[3], "前書き")
		checkLiteralLines(t, blocks[5], "見出し")
		checkLiteralLines(t, blocks[6], "補足")
		checkLiteralLines(t, blocks[7], "####### 範囲外", "  最後")
		if blocks[5].Level != 1 || blocks[6].Level != 6 {
			t.Fatalf("heading levels = %d, %d; want 1, 6", blocks[5].Level, blocks[6].Level)
		}
	})

	t.Run("literal unsupported blocks and thematic breaks", func(t *testing.T) {
		blocks := Parse("Setext は文字\n===\n    **字下げ**\n\t> 字下げ\n<a>html</a>\n[ref]: /path\n[^1]: 注\n$x^2$\n***\n_ _ _\n- - -")
		checkBlockKinds(t, blocks, BlockParagraph, BlockRule, BlockRule, BlockRule)
		checkLiteralLines(t, blocks[0], "Setext は文字", "===", "    **字下げ**", "\t> 字下げ", "<a>html</a>", "[ref]: /path", "[^1]: 注", "$x^2$")
	})

	t.Run("quote and list indentation", func(t *testing.T) {
		blocks := Parse("> - [x] 親\n>   2. 二桁の字下げ\n>      10. 三桁の字下げ\n>          + 四桁の字下げ\n>            続き\n>   - 第二項目\n> > 引用\n>\n> 引用の段落\n外側")
		checkBlockKinds(t, blocks, BlockQuote, BlockParagraph)
		quote := blocks[0].Children
		checkBlockKinds(t, quote, BlockList, BlockQuote, BlockBlank, BlockParagraph)
		checkBlockKinds(t, quote[1].Children, BlockParagraph)
		checkLiteralLines(t, quote[1].Children[0], "引用")
		checkLiteralLines(t, quote[3], "引用の段落")
		checkLiteralLines(t, blocks[1], "外側")

		checkBlockKinds(t, quote[0].Children, BlockListItem)
		parent := quote[0].Children[0]
		checkBlockKinds(t, parent.Children, BlockParagraph, BlockList, BlockList)
		checkLiteralLines(t, parent.Children[0], "[x] 親")
		checkBlockKinds(t, parent.Children[2].Children, BlockListItem)
		checkLiteralLines(t, parent.Children[2].Children[0].Children[0], "第二項目")
		for i, want := range []string{"2.", "10.", "+"} {
			checkBlockKinds(t, parent.Children[1].Children, BlockListItem)
			item := parent.Children[1].Children[0]
			if item.Marker != want {
				t.Fatalf("depth %d: marker = %q, want %q", i, item.Marker, want)
			}
			if want == "+" {
				checkBlockKinds(t, item.Children, BlockParagraph)
				checkLiteralLines(t, item.Children[0], "四桁の字下げ", "続き")
			} else {
				checkBlockKinds(t, item.Children, BlockParagraph, BlockList)
			}
			parent = item
		}
	})

	t.Run("list markers and continuation columns", func(t *testing.T) {
		longMarker := strings.Repeat("9", 40) + ")"
		blocks := Parse("09. 親\n    続き\n    - 子\n" + longMarker + " 長い番号\n" + strings.Repeat(" ", len(longMarker)+1) + "続き\n-\tタブ\n\t- タブの子\n-     # 構文でない字下げ")
		checkBlockKinds(t, blocks, BlockList, BlockList)
		ordered, bullets := blocks[0].Children, blocks[1].Children
		checkBlockKinds(t, ordered, BlockListItem, BlockListItem)
		checkBlockKinds(t, bullets, BlockListItem, BlockListItem)
		if ordered[0].Marker != "09." || ordered[1].Marker != longMarker {
			t.Fatalf("markers = %q, %q; want %q, %q", ordered[0].Marker, ordered[1].Marker, "09.", longMarker)
		}
		checkBlockKinds(t, ordered[0].Children, BlockParagraph, BlockList)
		checkLiteralLines(t, ordered[0].Children[0], "親", "続き")
		checkLiteralLines(t, ordered[1].Children[0], "長い番号", "続き")
		checkBlockKinds(t, bullets[0].Children, BlockParagraph, BlockList)
		checkLiteralLines(t, bullets[0].Children[0], "タブ")
		checkLiteralLines(t, bullets[0].Children[1].Children[0].Children[0], "タブの子")
		checkLiteralLines(t, bullets[1].Children[0], "    # 構文でない字下げ")
	})

	t.Run("deep mixtures", func(t *testing.T) {
		const depth = 2048
		blocks := Parse(strings.Repeat("> - ", depth) + "最深部\n" + strings.Repeat(">   ", depth) + "続き\n外側")
		checkBlockKinds(t, blocks, BlockQuote, BlockParagraph)
		checkLiteralLines(t, blocks[1], "外側")
		blocks = blocks[:1]
		for range depth {
			for _, kind := range []BlockKind{BlockQuote, BlockList, BlockListItem} {
				checkBlockKinds(t, blocks, kind)
				blocks = blocks[0].Children
			}
		}
		checkBlockKinds(t, blocks, BlockParagraph)
		checkLiteralLines(t, blocks[0], "最深部", "続き")
	})

	t.Run("deep list and consecutive blanks", func(t *testing.T) {
		const depth = 4096
		blocks := Parse(strings.Repeat("- ", depth) + "最深部" + strings.Repeat("\n", depth))
		for range depth {
			checkBlockKinds(t, blocks, BlockList)
			checkBlockKinds(t, blocks[0].Children, BlockListItem)
			blocks = blocks[0].Children[0].Children
		}
		if len(blocks) != depth+1 || blocks[0].Kind != BlockParagraph {
			t.Fatalf("innermost item has %d children, want paragraph and %d blank lines", len(blocks), depth)
		}
		for i, block := range blocks[1:] {
			if block.Kind != BlockBlank {
				t.Fatalf("child %d has kind %v, want blank", i+1, block.Kind)
			}
		}
	})

	t.Run("table rows and inline cells", func(t *testing.T) {
		blocks := Parse("直前の段落\n|　題　| **説明** | 成否 |\n| :--- | :---: | ---: |\n" +
			"| 左\\|右 | `a\\|b` | [済](details) | 余分 |\n" +
			`接尾\\| **次** | 未` + "\n一列\n\n後の段落")
		checkBlockKinds(t, blocks, BlockParagraph, BlockTable, BlockBlank, BlockParagraph)
		checkLiteralLines(t, blocks[0], "直前の段落")
		checkLiteralLines(t, blocks[3], "後の段落")
		table := blocks[1].Table
		text := func(s string) []Inline { return []Inline{{Kind: InlineText, Text: s}} }
		want := &Table{
			Align: []Alignment{AlignLeft, AlignCenter, AlignRight},
			Rows: [][][]Inline{
				{text("　題　"), {{Kind: InlineStrong, Children: text("説明")}}, text("成否")},
				{text("左|右"), {{Kind: InlineCode, Marker: "`", Text: "a|b"}}, {{Kind: InlineLink, Target: "details", Children: text("済")}}, text("余分")},
				{text(`接尾\`), {{Kind: InlineStrong, Children: text("次")}}, text("未")},
				{text("一列")},
			},
		}
		if !reflect.DeepEqual(table, want) {
			t.Fatalf("table\n got: %#v\nwant: %#v", table, want)
		}
	})

	t.Run("table delimiter must match header", func(t *testing.T) {
		for _, lines := range [][]string{
			{"| 一 | 二 |"},
			{"| 一 | 二 |", "| --- |"},
			{"| 一 | 二 |", "| --- | : : |"},
			{"| 一 | 二 |", "    | --- | --- |"},
			{"    | 一 | 二 |", "| --- | --- |"},
		} {
			blocks := Parse(strings.Join(lines, "\n"))
			checkBlockKinds(t, blocks, BlockParagraph)
			checkLiteralLines(t, blocks[0], lines...)
		}
	})
}

func TestMarkdownFenceMatching(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		want        Fence
		trailing    bool
	}{
		{
			name:     "same character and at least the opening run",
			input:    "  ````go title　 \n~~~\n```\n````lang\n    ````\n\n  `````\t \n後の段落",
			want:     Fence{Open: "  ````go title　 ", Close: "  `````\t ", Language: "go title　", Lines: []string{"~~~", "```", "````lang", "    ````", ""}},
			trailing: true,
		},
		{
			name:  "unclosed tilde fence includes physical lines to end",
			input: "~~~~lang`mode\n~~~\n`````\n**そのまま**\n\n",
			want:  Fence{Open: "~~~~lang`mode", Language: "lang`mode", Lines: []string{"~~~", "`````", "**そのまま**", "", ""}},
		},
		{
			name:  "matching tilde fence",
			input: "~~~text\n字面\n~~~",
			want:  Fence{Open: "~~~text", Close: "~~~", Language: "text", Lines: []string{"字面"}},
		},
		{
			name:  "empty closed fence",
			input: "```\n```",
			want:  Fence{Open: "```", Close: "```"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocks := Parse(tc.input)
			if tc.trailing {
				checkBlockKinds(t, blocks, BlockFence, BlockParagraph)
				checkLiteralLines(t, blocks[1], "後の段落")
			} else {
				checkBlockKinds(t, blocks, BlockFence)
			}
			if got := blocks[0].Fence; !reflect.DeepEqual(got, &tc.want) {
				t.Fatalf("fence\n got: %#v\nwant: %#v", got, &tc.want)
			}
		})
	}

	t.Run("nested fence does not consume enclosing text", func(t *testing.T) {
		blocks := Parse("> - ~~~txt\n>     **literal**\n>   ~~\n> 別の引用段落\n外側")
		checkBlockKinds(t, blocks, BlockQuote, BlockParagraph)
		quote := blocks[0].Children
		checkBlockKinds(t, quote, BlockList, BlockParagraph)
		checkLiteralLines(t, quote[1], "別の引用段落")
		checkLiteralLines(t, blocks[1], "外側")
		item := quote[0].Children[0]
		checkBlockKinds(t, item.Children, BlockFence)
		if got, want := item.Children[0].Fence, (&Fence{Open: "~~~txt", Language: "txt", Lines: []string{"  **literal**", "~~"}}); !reflect.DeepEqual(got, want) {
			t.Fatalf("fence\n got: %#v\nwant: %#v", got, want)
		}
	})

	t.Run("invalid backtick info is not a fence", func(t *testing.T) {
		blocks := Parse("```lang`mode\n次の行")
		checkBlockKinds(t, blocks, BlockParagraph)
		checkLiteralLines(t, blocks[0], "```lang`mode", "次の行")
	})
}

func checkBlockKinds(t *testing.T, blocks []Block, want ...BlockKind) {
	t.Helper()
	if len(blocks) != len(want) {
		t.Fatalf("got %d blocks, want %d (kinds: %v)", len(blocks), len(want), want)
	}
	for i, kind := range want {
		if blocks[i].Kind != kind {
			t.Fatalf("block %d has kind %v, want %v", i, blocks[i].Kind, kind)
		}
	}
}

func checkLiteralLines(t *testing.T, block Block, lines ...string) {
	t.Helper()
	var want [][]Inline
	for _, text := range lines {
		want = append(want, []Inline{{Kind: InlineText, Text: text}})
	}
	if !reflect.DeepEqual(block.Lines, want) {
		t.Fatalf("literal lines\n got: %#v\nwant: %#v", block.Lines, want)
	}
}
