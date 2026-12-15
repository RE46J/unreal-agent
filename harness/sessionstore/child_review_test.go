package sessionstore_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// By is empty for the parent's own assessment and "harness" for the check the
// harness ran; anything else is not a review this build can read.
func TestChildReviewAcceptsOnlyTheParentOrTheHarness(t *testing.T) {
	review := func(by string) sessionstore.HostRecord {
		return sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostChildReview, ChildReview: &sessionstore.ChildReview{
			InputID: "machine-check:op", Handle: "op", ChildID: "child-op", Decision: "accept", By: by, Reason: "passed",
		}}
	}
	for _, by := range []string{"", sessionstore.ReviewByHarness} {
		if err := review(by).Validate(); err != nil {
			t.Fatalf("review by %q: %v", by, err)
		}
	}
	for _, by := range []string{"harness ", "parent", "HARNESS", "deepseek"} {
		if err := review(by).Validate(); err == nil {
			t.Fatalf("review by %q was accepted", by)
		}
	}
	// An omitted By stays absent from the record, so older records read the same.
	encoded, err := json.Marshal(review(""))
	if err != nil {
		t.Fatal(err)
	}
	var round sessionstore.HostRecord
	if err := json.Unmarshal(encoded, &round); err != nil {
		t.Fatal(err)
	}
	if round.ChildReview == nil || round.ChildReview.By != "" || round.ChildReview.Decision != "accept" {
		t.Fatalf("round trip = %+v", round.ChildReview)
	}
}
