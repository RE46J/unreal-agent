package contextbuilder

import (
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/record"
)

func TestRebuildPrioritizesRelevantDecisionAndPendingEvidence(t *testing.T) {
	var s contextstate.State
	loc := func(seq uint64) record.Locator { return record.Item("fixture", seq) }
	s.Decisions = map[string]contextstate.Decision{
		"current": {ID: "current", Children: []string{"review"}, Locator: loc(2)},
		"recent":  {ID: "recent", Locator: loc(30)},
	}
	s.Children.Current = map[string]contextstate.Child{
		"review":  {Handle: "review", State: contextstate.ChildFinished, Accept: contextstate.AcceptPending, Report: loc(3), LastEvent: loc(3), Evidence: contextstate.Evidence{Sources: []record.Locator{loc(3)}}},
		"settled": {Handle: "settled", State: contextstate.ChildFinished, Report: loc(40), LastEvent: loc(40), Accept: contextstate.AcceptAccepted},
	}
	parts := windowStateSections(&s)
	for _, part := range parts {
		if part.count > 0 {
			part.selectPrefix(1)
		}
		if len(s.Decisions) > 0 {
			break
		}
	}
	if s.Decisions["current"].ID == "" || len(s.Decisions) != 1 || s.Children.Current["review"].Report != loc(3) || len(s.Children.Current) != 1 {
		t.Fatalf("bad active projection: %+v %+v", s.Decisions, s.Children)
	}
}
