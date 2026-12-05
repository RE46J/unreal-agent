package delegation

import (
	"strings"
	"testing"
)

// The guidance sizes and briefs children; it must not cap their number.
func TestGuidanceAssignsOutcomesWithoutLimits(t *testing.T) {
	for _, want := range []string{"Assign outcomes, not steps", "Do a single read-only check yourself", "what is already known and where", "Size the verification to the risk", "Children report once when done"} {
		if !strings.Contains(Guidance, want) {
			t.Fatalf("guidance lacks %q", want)
		}
	}
	for _, banned := range []string{"at most", "no more than", "limit"} {
		if strings.Contains(strings.ToLower(Guidance), banned) {
			t.Fatalf("guidance adds a limit: %q", banned)
		}
	}
}
