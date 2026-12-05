package tui

import "testing"

func TestWrapLineGlyphViews(t *testing.T) {
	input := textLine("ab cd ", normal)
	rows := wrapLine(input, 3, false, 0)
	if len(rows) != 2 || rows[0].plain() != "ab" || rows[1].plain() != "cd " {
		t.Fatalf("unexpected soft wrap: %+v", rows)
	}
	for i, offset := range []int{0, 3} {
		row := rows[i]
		if &row[0] != &input[offset] || cap(row) != len(row) {
			t.Fatalf("row %d is not a bounded view of the input", i)
		}
	}
	_ = append(rows[0], glyph{text: "X", width: 1})
	if input.plain() != "ab cd " || rows[1].plain() != "cd " {
		t.Fatal("appending to one row overwrote input glyphs")
	}

	rows = wrapLine(textLine("  a", normal), 2, false, 0)
	if len(rows) != 2 || rows[0] == nil || len(rows[0]) != 0 || cap(rows[0]) != 0 || rows[1].plain() != "a" {
		t.Fatalf("expected an empty trimmed row followed by a, got %+v", rows)
	}
	if rows := wrapLine(make(line, 0), 2, false, 0); len(rows) != 1 || rows[0] != nil {
		t.Fatalf("expected one nil row for empty input, got %+v", rows)
	}
}

func TestWrapLinePaddedContinuation(t *testing.T) {
	input := textLine(" abcd", strong)
	rows := wrapLine(input, 3, true, 1)
	if len(rows) != 2 || rows[0].plain() != " ab" || rows[1].plain() != " cd" {
		t.Fatalf("unexpected hard wrap: %+v", rows)
	}
	if rows[1][0].style != normal || rows[1][1] != input[3] || &rows[1][1] == &input[3] {
		t.Fatal("expected neutral padding followed by copied input glyphs")
	}
}
