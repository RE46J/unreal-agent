package native

import (
	"regexp"
	"slices"
	"testing"
)

func TestExcerptBudgetAndUnorderedRanges(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		f := fileLines{data: []byte("猫\n\nx\r\n末尾"), indexed: indexed}
		for _, tc := range []struct {
			start, lines, limit int
			content             string
			cut                 bool
		}{
			{20, 1, 10, "", false}, {3, 1, 3, "x\r\n", false}, {2, 2, 4, "\nx\r\n", false},
			{0, 1, 2, "", true}, {1, 1, 4, "猫\n", false}, {1, 2, 4, "猫\n", true},
			{4, 0, 5, "末", true}, {4, 1, 6, "末尾", false}, {5, 1, 2, "", false},
		} {
			got := f.readRange(LineRange{StartLine: tc.start, Lines: tc.lines}, tc.limit)
			if got.StartLine != max(tc.start, 1) || got.Content != tc.content || got.Truncated != tc.cut {
				t.Fatalf("indexed=%v request=%+v got=%+v", indexed, tc, got)
			}
		}
	}
}

func TestGrepContextAdjacentEmptyAndUTF8(t *testing.T) {
	data := []byte("猫\n\nAB\n\n犬\n")
	for _, budget := range []int{11, 13} {
		var out Result
		used := 0
		full := grepMatches(&out, "p", data, regexp.MustCompile("(?i)^ab$"), Request{MaxBytes: budget, Limit: 1, ContextLines: 3}, &used)
		if len(out.Matches) != 1 {
			t.Fatal(out)
		}
		m := out.Matches[0]
		last := "犬"
		if budget < 13 {
			last = ""
		}
		if full != (budget < 13) || m.Line != 3 || m.Text != "AB" || !slices.Equal(m.Before, []string{"猫", ""}) || !slices.Equal(m.After, []string{"", last}) || used > budget {
			t.Fatalf("budget=%d full=%v used=%d match=%#v", budget, full, used, m)
		}
	}
	var out Result
	used := 0
	grepMatches(&out, "p", data, regexp.MustCompile("^$"), Request{MaxBytes: 64, Limit: 10}, &used)
	if len(out.Matches) != 3 || out.Matches[2].Line != 6 {
		t.Fatalf("final empty line: %+v", out)
	}
}
