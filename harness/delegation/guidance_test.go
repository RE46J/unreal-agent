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

// Batching names the tools to work in the workspace with, and Bash for the
// rest, so the rule points at the same tools as the tool descriptions (2-1).
func TestBatchingPointsReadsAndSearchesAtTheTools(t *testing.T) {
	for _, want := range []string{"issue them in one response", "read, grep, glob, edit and write tools rather than Bash", "use Bash for git, builds, tests and scripts", "Finish still goes alone"} {
		if !strings.Contains(Batching, want) {
			t.Fatalf("batching lacks %q", want)
		}
	}
}
