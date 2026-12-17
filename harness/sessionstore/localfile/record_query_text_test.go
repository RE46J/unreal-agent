package localfile

import (
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/record"
)

func TestRecordTextFilterOnlyRejectsDefiniteMisses(t *testing.T) {
	for _, tc := range []struct {
		kinds      recordKinds
		query      record.Kind
		wire, term string
		want       bool
	}{
		{kindAssistant, "", `{"Text":"猫"}`, "犬", false},
		{kindAssistant, record.AssistantMessage, `{"Text":"猫"}`, "猫", true},
		{kindAssistant, "", `{"Text":"\u732b"}`, "猫", true},
		{kindCall | kindAssistant, "", `{"Text":"猫\n犬"}`, "猫\n犬", true},
		{kindCall, record.ToolCall, `{"Arguments":"\"a\""}`, "\"a\"", true},
		{kindAssistant, record.SessionItem, `{"Text":"a\nb"}`, "a\nb", false},
		{kindError, "", `{"OriginalError":"YWJj"}`, "abc", true},
		{kindArtifact, "", `{"Path":"artifact"}`, "file content", true},
		{kindReport, "", `{}`, "report", true},
		{kindPeer, "", `{}`, "peer", true},
		{kindUser, "", `{}`, "user", true},
		{0, "", `{}`, "absent", false},
		{0, "", `{}`, "", true},
	} {
		item := recordQueryItem{Kinds: tc.kinds}
		if got := item.mayContain(tc.query, []byte(tc.wire), []byte(tc.term)); got != tc.want {
			t.Fatalf("unexpected candidate %v for %+v", got, tc)
		}
		item.CheckAccess = true
		if !item.mayContain(tc.query, []byte(tc.wire), []byte(tc.term)) {
			t.Fatal("permission check was bypassed")
		}
	}
}

func TestRecordTextPrunesShortRawItemsOnly(t *testing.T) {
	item := recordQueryItem{Span: recordQuerySpan{Size: 3}}
	query := record.Query{Text: "longer"}
	if item.matches(query, "") {
		t.Fatal("impossible raw match")
	}
	item.Kinds = kindArtifact
	if !item.matches(query, "") {
		t.Fatal("artifact may be larger than the reference")
	}
	query.Kind = record.SessionItem
	if item.matches(query, "") {
		t.Fatal("verbatim query cannot match")
	}
}
