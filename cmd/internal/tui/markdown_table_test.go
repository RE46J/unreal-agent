package tui

import (
	"slices"
	"strings"
	"testing"
)

func TestMarkdownTableLayout(t *testing.T) {
	check := func(t *testing.T, source string, width int, theme Theme, want ...string) {
		t.Helper()
		rows := entryBody(Entry{Role: "agent", Text: source}, width, theme)
		got := make([]string, len(rows))
		for i, row := range rows {
			got[i] = row.text.plain()
			if row.text.width() > width || row.seam != "" {
				t.Errorf("row %d: width = %d (maximum %d), seam = %q", i, row.text.width(), width, row.seam)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("width %d: got %q\nwant     %q", width, got, want)
		}
	}

	t.Run("natural width and alignment at grapheme boundaries", func(t *testing.T) {
		const source = "| e\u0301 | 題 | R | left |\n| :--- | :---: | ---: | --- |\n| 全角 | a | 結合 | longer |\n| aa | 看板 | x | x |"
		check(t, source, 27, Theme{},
			"e\u0301    │  題  │    R │ left",
			"─────┼──────┼──────┼───────",
			"全角 │  a   │ 結合 │ longer",
			"aa   │ 看板 │    x │ x")
	})

	t.Run("six-cell floor and four-line limit", func(t *testing.T) {
		const start = "| A | B |\n| --- | --- |\n| "
		const end = " | 木木 |\n| 次 | 値 |"
		four := start + strings.Repeat("猫", 12) + end
		five := start + strings.Repeat("猫", 13) + end
		check(t, four, 13, Theme{},
			"A      │ B",
			"───────┼─────",
			"猫猫猫 │ 木木",
			"猫猫猫 │ ",
			"猫猫猫 │ ",
			"猫猫猫 │ ",
			"───────┼─────",
			"次     │ 値")
		check(t, four, 12, Theme{},
			"A │ 猫猫猫猫", "  │ 猫猫猫猫", "  │ 猫猫猫猫", "B │ 木木",
			"──┼─────────", "A │ 次", "B │ 値")
		check(t, five, 13, Theme{},
			"A │ 猫猫猫猫", "  │ 猫猫猫猫", "  │ 猫猫猫猫", "  │ 猫", "B │ 木木",
			"──┼──────────", "A │ 次", "B │ 値")
	})

	t.Run("longest alphanumeric word is capped at sixteen cells", func(t *testing.T) {
		const source = "| A | B |\n| --- | --- |\n| ABCDEFGHIJKLMNOP1234 | Z |"
		check(t, source, 20, Theme{},
			"A                │ B",
			"─────────────────┼──",
			"ABCDEFGHIJKLMNOP │ Z",
			"1234             │ ")
		check(t, source, 19, Theme{},
			"A │ ABCDEFGHIJKLMNO", "  │ P1234", "B │ Z")
	})

	t.Run("path punctuation keeps an eleven-cell word together", func(t *testing.T) {
		const source = "| A | B |\n| --- | --- |\n| a/b_c-d.e:f g | Z |"
		check(t, source, 15, Theme{},
			"A           │ B",
			"────────────┼──",
			"a/b_c-d.e:f │ Z",
			"g           │ ")
		check(t, source, 14, Theme{},
			"A │ a/b_c-d.e:", "  │ f g", "B │ Z")
	})

	t.Run("spare cell goes to the column with wider natural width", func(t *testing.T) {
		const source = "| A | B |\n| --- | --- |\n| 猫猫猫猫猫猫 | 木木木木木木木 |"
		check(t, source, 18, Theme{}, "A      │ B", "───────┼──────────", "猫猫猫 │ 木木木木", "猫猫猫 │ 木木木")
	})

	t.Run("ragged rows add an empty header and preserve missing values", func(t *testing.T) {
		const source = "| H | C |\n| --- | ---: |\n| 一 |\n| 二 | y | \"a\\|b\" |"
		check(t, source, 20, Theme{}, "H  │ C │ ", "───┼───┼──────", "一 │   │ ", "二 │ y │ \"a|b\"")
		check(t, source, 12, Theme{}, "H │ 一", "C │ ", "  │ ", "──┼─────────", "H │ 二", "C │ y", "  │ \"a|b\"")
		check(t, source, 12, Theme{ASCII: true}, "H | 一", "C | ", "  | ", "--+---------", "H | 二", "C | y", "  | \"a|b\"")
	})

	t.Run("vertical pairs reuse glyph styles and hyperlinks", func(t *testing.T) {
		const source = "| `key` | B | C | D | E | F | G | H | I | J | K | L | M | N |\n" +
			"| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n" +
			"| **bold** `fmt` [web](https://x.io) |"
		for _, theme := range []Theme{{Hyperlinks: true}, {ASCII: true, NoColor: true, Hyperlinks: true}} {
			sep, key, code := "│", "key", "fmt"
			if theme.ASCII {
				sep, key, code = "|", "`key`", "`fmt`"
			}
			rows := entryBody(Entry{Role: "agent", Text: source}, 42, theme)
			if got, want := rows[0].text.plain(), key+" "+sep+" bold "+code+" web (https://x.io)"; got != want {
				t.Fatalf("vertical row with theme %+v: got %q, want %q", theme, got, want)
			}
			painted := rows[0].text.paint(theme)
			codeStyle, keyStyle := "\x1b[36m", "\x1b[1;36m"
			if theme.NoColor {
				codeStyle, keyStyle = "", "\x1b[1m"
			}
			for _, part := range []string{keyStyle + key, "\x1b[2m " + sep + " ", "\x1b[1mbold", codeStyle + code,
				"\x1b]8;;https://x.io\x1b\\web", "\x1b[2mhttps://x.io"} {
				if !strings.Contains(painted, part) {
					t.Errorf("row with theme %+v is missing %q: %q", theme, part, painted)
				}
			}
		}
	})

	t.Run("plain keeps the source and a pending header is prose", func(t *testing.T) {
		const head = "| **Title** |"
		check(t, head, 24, Theme{}, "| Title |")
		check(t, head+"\n| --- |\n| `id` |", 24, Theme{Plain: true, ASCII: true}, head, "| --- |", "| `id` |")
	})
}
