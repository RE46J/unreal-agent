package markdown

import (
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/terminaltext"
)

// The Markdown from the design's recommended layout, without a final newline.
const markdownExample = "## 表とコードの直し\n" +
	"**3件**を直しました。`wrapLine()` の字下げと表の幅です。\n\n" +
	"- 表：全角の幅で列をそろえる\n" +
	"  - 収まらないときは列の中で折り返し、それでも無理なら縦に並べる\n" +
	"- コード：長い行は折り返して `↪` を付ける\n\n" +
	"| 項目 | 説明 | 状態 |\n" +
	"|:---|:---:|---:|\n" +
	"| 描画 | 全角の文字を含む長めの説明文で、列が収まらない場合を確かめるための行 | 済み |\n" +
	"| copy | 元の Markdown | 未 |\n\n" +
	"```go\n" +
	"fmt.Println(\"とても長い行です。端末の幅を超えたときに折り返すか、はみ出すかを確かめるための行です。\")\n" +
	"```"

func FuzzMarkdownParse(f *testing.F) {
	for _, seed := range []string{
		"", markdownExample,
		"**注意:**この行\n一行の*途中\nまで*\n![画像](img.png)と[リンク](https://example.com/道?q=a)",
		"~~~go\nvar s = `コード`\n```\n~~\n~~~~\n末尾",
		"| 見出し | 説明 |\n| --- | ---: |\n| `a\\|b` | **強調** | 余り |\n次の行",
		"> 09. 一番\n>     - 二番\n> > **三番**\n\n- [x] 完了",
		"## 前\x1b[31m後\n[本文](https://example.com/\x1b]8;;oops\a道)",
		strings.Repeat("> ", 2048) + "最深部",
		strings.Repeat("- ", 2048) + "項目" + strings.Repeat("\n", 2048) + "続き",
		strings.Repeat("[**", 2048) + "末尾",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		clean := terminaltext.Clean(input)
		var content strings.Builder
		writeBlockContent(&content, Parse(clean))
		if got, want := nonMarkdownContent(content.String()), nonMarkdownContent(clean); got != want {
			t.Fatalf("non-syntax content changed: got %q, want %q", got, want)
		}
	})
}

// Compare the order and multiplicity of non-syntax characters. Compare code
// from its literal lines, and include link destinations and original list
// numbers: removing the display markers must not remove their contents.
// ASCII layout whitespace is excluded (lists and tables consume some of it),
// but whitespace such as the Japanese ideographic space is content.
func nonMarkdownContent(s string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(" \t\n#>*_~`[]()!<\\|:+-", r) {
			return -1
		}
		return r
	}, s)
}

func writeBlockContent(out *strings.Builder, blocks []Block) {
	for _, block := range blocks {
		if block.Kind == BlockListItem {
			out.WriteString(block.Marker)
		}
		for _, line := range block.Lines {
			writeInlineContent(out, line)
		}
		if block.Fence != nil {
			out.WriteString(block.Fence.Open)
			for _, line := range block.Fence.Lines {
				out.WriteString(line)
			}
			out.WriteString(block.Fence.Close)
		}
		if block.Table != nil {
			for _, row := range block.Table.Rows {
				for _, cell := range row {
					writeInlineContent(out, cell)
				}
			}
		}
		writeBlockContent(out, block.Children)
	}
}

func writeInlineContent(out *strings.Builder, items []Inline) {
	for _, item := range items {
		out.WriteString(item.Text)
		writeInlineContent(out, item.Children)
		if item.Kind == InlineLink || item.Kind == InlineImage {
			out.WriteString(item.Target)
		}
	}
}

func BenchmarkMarkdownParse(b *testing.B) {
	clean := terminaltext.Clean(markdownExample)
	b.SetBytes(int64(len(clean)))
	for b.Loop() {
		Parse(clean)
	}
}
