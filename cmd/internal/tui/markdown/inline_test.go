package markdown

import (
	"reflect"
	"testing"
)

func TestMarkdownInlineCJKEmphasis(t *testing.T) {
	text := func(s string) Inline { return Inline{Kind: InlineText, Text: s} }
	span := func(kind InlineKind, children ...Inline) Inline {
		return Inline{Kind: kind, Children: children}
	}
	strong := func(children ...Inline) Inline { return span(InlineStrong, children...) }
	code := func(marker, s string) Inline { return Inline{Kind: InlineCode, Marker: marker, Text: s} }
	link := func(kind InlineKind, target string, children ...Inline) Inline {
		return Inline{Kind: kind, Target: target, Children: children}
	}
	auto := func(s string) Inline { return Inline{Kind: InlineAutoLink, Text: s, Target: s} }

	for _, tt := range []struct {
		name, line string
		want       []Inline
	}{
		{"CJK closing quote", "**「太字」**の説明", []Inline{strong(text("「太字」")), text("の説明")}},
		{"colon", "**注意:**この行", []Inline{strong(text("注意:")), text("この行")}},
		{"code in bold", "**`code()`**を呼ぶ", []Inline{strong(code("`", "code()")), text("を呼ぶ")}},
		{"CJK surrounding text", "これは**太字**です", []Inline{text("これは"), strong(text("太字")), text("です")}},
		{"CJK surrounding quotes", "「**太字**」と書く", []Inline{text("「"), strong(text("太字")), text("」と書く")}},
		{"snake case", "snake_case_name", []Inline{text("snake_case_name")}},
		{"emphasis kinds", "漢_斜体_字 __太字__ *斜体* ***両方*** ~~取消~~ ~そのまま~", []Inline{
			text("漢"), span(InlineEmphasis, text("斜体")), text("字 "), span(InlineStrong, text("太字")), text(" "),
			span(InlineEmphasis, text("斜体")), text(" "), span(InlineStrongEmphasis, text("両方")), text(" "),
			span(InlineStrike, text("取消")), text(" ~そのまま~"),
		}},
		{"adjacent emphasis closers", "**太字と *斜体***、*斜体と **太字***", []Inline{
			strong(text("太字と "), span(InlineEmphasis, text("斜体"))), text("、"),
			span(InlineEmphasis, text("斜体と "), strong(text("太字"))),
		}},
		{"unclosed, ASCII flanks and Unicode whitespace", "前 **未閉じ　 _開かない。 _a_b *　空白*", []Inline{text("前 **未閉じ　 _開かない。 _a_b *　空白*")}},
		{"code and escaping", "\\*前\\* \\| \\字 ``a` \\* **b**　`` ``未閉じ", []Inline{
			text("*前* | \\字 "), code("``", "a` \\* **b**　"), text(" ``未閉じ"),
		}},
		{"links, image and nested parentheses", `[**資料**](https://example.com/a_(b)) ![画像](img\(1\).png) [名前 [補足]](relative)`, []Inline{
			link(InlineLink, "https://example.com/a_(b)", strong(text("資料"))), text(" "),
			link(InlineImage, "img(1).png", text("画像")), text(" "), link(InlineLink, "relative", text("名前 [補足]")),
		}},
		{"bare and angle URLs", "see (https://example.com/a_(b)). <https://example.net/資料'a>。foohttps://example.com", []Inline{
			text("see ("), auto("https://example.com/a_(b)"), text("). "), auto("https://example.net/資料'a"), text("。foohttps://example.com"),
		}},
		{"bare URLs next to markup", "**https://example.com/a*b** [https://example.net/b](relative) https://example.net/\\*", []Inline{
			strong(auto("https://example.com/a*b")), text(" "), link(InlineLink, "relative", auto("https://example.net/b")), text(" https://example.net/*"),
		}},
		{"literal unsupported syntax", `[text][id] [^ref] $x^2$ <b data-value="<**x**>"> <https://example.com/%00> [title](url "title") [unfinished](a(b)`, []Inline{
			text(`[text][id] [^ref] $x^2$ <b data-value="<**x**>"> <https://example.com/%00> [title](url "title") [unfinished](a(b)`),
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseInline(tt.line); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("parseInline(%q)\n got: %#v\nwant: %#v", tt.line, got, tt.want)
			}
		})
	}
}
