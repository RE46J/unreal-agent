package markdown

import (
	"strings"
	"testing"
)

func TestMarkdownPreviewSyntax(t *testing.T) {
	for _, tt := range []struct{ name, source, want string }{
		{"heading and emphasis", "   ## 「**太字**」 __強調__ *斜体* _傾き_ ~~取消~~。 ##", "「太字」 強調 斜体 傾き 取消。"},
		{"nested emphasis", "**太字と *斜体***、*斜体と **太字***", "太字と 斜体、斜体と 太字"},
		{"literal flanks", "snake_case_name #not-a-heading **未閉じ", "snake_case_name #not-a-heading **未閉じ"},
		{"escape and code", "\\*逃がす\\* \\# \\日 `` `a` \\* **b** ``", "*逃がす* # \\日  `a` \\* **b** "},
		{"link labels and balanced targets", `[**資料**](https://example.com/a_(b)) [名前 [補足]](relative) [escaped](img\(1\).png)`, "資料 名前 [補足] escaped"},
		{"unsupported destination", `[題](url "title") [続](one) [unfinished](a(b)`, `[題](url "title") 続 [unfinished](a(b)`},
		{"verbatim constructs", `![**画像**](img.png) | <https://example.com> https://example.com/a_b <b data-value="<**x**>">text</b>`, `![**画像**](img.png) | <https://example.com> https://example.com/a_b <b data-value="<**x**>">text</b>`},
		{"URL edge markup", "**https://example.com/a*b** [https://example.net/b](relative)", "https://example.com/a*b https://example.net/b"},
		{"container prefixes", "> - ## **見出し** ##\n>   続く *本文*\n| **表** | `内容` |\n* * *", "> - 見出し >   続く 本文 | 表 | 内容 | * * *"},
		{"literal fenced and indented code", "> ```go\n> **中身**\n> ```\n    **字下げ**\n**最後**", "> ```go > **中身** > ```     **字下げ** 最後"},
		{"no cross-line inline match", "一行の**途中\n| ここまで**\n\n次", "一行の**途中 | ここまで**  次"},
		{"terminal newline", "末尾\n", "末尾 "},
		{"unsupported heading", "####### そのまま ##", "####### そのまま ##"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := Preview(tt.source, 200, false); got != tt.want {
				t.Fatalf("Preview = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMarkdownPreviewWidth(t *testing.T) {
	for _, tt := range []struct {
		name, source, want string
		width              int
		fold               bool
	}{
		{"empty width", "**猫**", "猫", 0, false},
		{"empty content", "#", "", 0, false},
		{"CJK overflow", "**日本**語を続ける", "日本語", 4, false},
		{"only exact fit", "[日本](u)", "日本", 4, false},
		{"joined emoji", "a*👩*‍💻b", "a👩‍💻", 1, false},
		{"combining across removed marks", "a**\u0301**b後", "a\u0301b", 1, false},
		{"combining after a link", "[a](target)\u0301b後", "a\u0301b", 1, false},
		{"four-cell tabs", "a\tb", "a  ", 2, false},
		{"no folding", "a　\n\n  **b**", "a　  ", 4, false},
		{"fold before measuring", "a　\n\n  **b**  \nc", "a b ", 3, true},
		{"fold surrounding space", "  **a**\n\t\u2003　", "a", 1, true},
		{"fold code whitespace after removing markers", "`a\t　b`", "a b", 3, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := Preview(tt.source, tt.width, tt.fold); got != tt.want {
				t.Fatalf("Preview = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMarkdownPreviewDistantDelimiters(t *testing.T) {
	long := strings.Repeat("長", 1<<16)
	for _, tt := range []struct{ name, source, want string }{
		{"far emphasis closer", "**猫" + long + "**", "猫長"},
		{"far unclosed emphasis", "**猫" + long, "**猫"},
		{"far code closer", "`猫" + long + "`", "猫長"},
		{"far unclosed code", "`猫" + long, "`猫"},
		{"far link closer", "[猫" + long + "](u)", "猫長"},
		{"long removed URL", "[猫](https://example.com/" + long + ")犬", "猫犬"},
		{"unclosed brackets", "[猫" + long, "[猫"},
		{"long unchanged line", "猫" + long, "猫長"},
		{"whole image remains literal", "![猫" + long + "](u)", "![猫"},
		{"far nested closers", "**猫 _" + long + "_**", "猫 "},
		{"next line does not close", "`猫" + long + "\n`", "`猫"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := Preview(tt.source, 2, false); got != tt.want {
				t.Fatalf("Preview = %q, want %q", got, tt.want)
			}
		})
	}
	cluster := "a" + strings.Repeat("\u0301", 1<<15)
	if got := Preview("[a](u)"+cluster[1:]+"x rest", 1, false); got != cluster+"x" {
		t.Fatalf("long grapheme split: got %d bytes, want %d", len(got), len(cluster)+1)
	}
}

func TestMarkdownPreviewStopsAfterVisiblePrefix(t *testing.T) {
	out := previewText{width: 2}
	source := "猫犬鳥" + strings.Repeat(" **未閉じ", 1<<16)
	rest := (&previewBlocks{}).line(source, &out)
	if !out.full || rest != source[len("猫犬鳥"):] || out.text.String() != "猫犬" {
		t.Fatalf("ordinary prefix did not stop before the tail: %q, consumed %d bytes", out.text.String(), len(source)-len(rest))
	}
}
