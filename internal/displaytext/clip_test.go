package displaytext

import (
	"strings"
	"testing"

	"github.com/rivo/uniseg"
)

func TestClipBytesMatchesGraphemeBoundaries(t *testing.T) {
	for _, s := range []string{"", "A日本語🇯🇵🇺🇸👩🏽‍💻e\u0301Z", "a\r\n☃️か\u3099.   #", "〔\u200d〕"} {
		for n := -1; n <= len(s)+1; n++ {
			g, end := uniseg.NewGraphemes(s), 0
			for g.Next() {
				_, next := g.Positions()
				if next > n {
					break
				}
				end = next
			}
			if got := ClipBytes(s, n); got != s[:end] {
				t.Fatalf("%q at %d: got %q, want %q", s, n, got, s[:end])
			}
		}
	}
	prefix := strings.Repeat("a", MessageBytes-2)
	if got := Message("\x1b[31m" + prefix + "e\u0301"); got != prefix {
		t.Fatal("cleaning or cluster split at message limit")
	}
}
