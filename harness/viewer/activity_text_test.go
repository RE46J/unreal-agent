package viewer

import (
	"strings"
	"testing"
)

func TestActivityTextClipsAtCompleteGrapheme(t *testing.T) {
	p := strings.Repeat("x", 159)
	wide := strings.Repeat("日", 159)
	for _, tc := range []struct{ input, want string }{
		{" \r\n  確認\t  済み  ", "確認 済み"},
		{p + "a", p + "a"},
		{p + "ab", p + "a..."},
		{p + "a\u0301", p + "..."},
		{p + "a\u0301続", p + "..."},
		{p + "a続", p + "a..."},
		{p + "🇯🇵", p + "..."},
		{wide + "本", wide + "本"},
		{wide + "本語", wide + "本..."},
		{wide + "👩🏽‍💻", wide + "..."},
	} {
		if got := short(tc.input); got != tc.want {
			t.Fatalf("short(%q)=%q, want %q", tc.input, got, tc.want)
		}
	}
}
