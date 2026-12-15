package subagent

import (
	"reflect"

	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

// Hooks for the external tests of the archived spend summary.

const SpendSummaryVersion = spendSummaryVersion

// SpendSummaryTypes are the type that a spend summary stores and the node
// type that a replay projects into.
var SpendSummaryTypes = [2]reflect.Type{reflect.TypeFor[spendSummary](), reflect.TypeFor[usageNode]()}

// SpendSummaryEnd returns the record identity in a stored spend summary.
func SpendSummaryEnd(data []byte, id session.ID) (localfile.ArchivedAnalysisEnd, error) {
	s, err := decodeSpendSummary(data, id)
	return s.End, err
}

// CanonicalSpendSummary encodes a stored spend summary again without the
// identity of its record, which is not a derivation.
func CanonicalSpendSummary(data []byte, id session.ID) ([]byte, error) {
	s, err := decodeSpendSummary(data, id)
	if err != nil {
		return nil, err
	}
	s.End = localfile.ArchivedAnalysisEnd{}
	return encodeSpendSummary(s)
}
