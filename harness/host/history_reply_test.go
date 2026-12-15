package host

import (
	"fmt"
	"slices"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// A reply record is spoken agent text: it ends a folded background run
// instead of joining it, and the public projection passes it through as a
// canonical HostRecord.
func TestHistoryReplyEndsFoldedRun(t *testing.T) {
	s := &Session{}
	add := func(kind sessionstore.ItemKind, data any) {
		appendHistoryFixture(s, sessionstore.Item{Kind: kind, Data: data})
	}
	call := func(name string) llm.Item {
		return llm.Item{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: name, Name: name, Arguments: `{}`}}
	}
	respond := func(output ...llm.Item) {
		add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: "t", Response: llm.Response{Output: output}})
	}
	add(sessionstore.ItemInput, inbox.Input{ID: "report", Kind: inbox.InputPeer, Payload: []byte(`{"Version":1,"Sender":"child","Target":"s","Handle":"h","Kind":"ended","Text":"done"}`)})
	respond(call("Bash"))
	add(sessionstore.ItemHostRecord, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostReply, Reply: &sessionstore.Reply{
		InputID: "user-1", Class: sessionstore.ReplyClassAnswer, Text: "進んでいます",
	}})
	respond(call("Bash"))
	add(sessionstore.ItemTurn, session.Turn{ID: "t", Type: session.TurnRegular})
	// The peer note and the first Bash run form one run; the reply ends it.
	// A page starting at the reply carries no prefix, and a page starting
	// after it sees only the later run.
	first := &HistoryWork{Entries: 2, Tools: 1, Turns: []session.TurnID{"t"}, Reports: []session.ID{"child"}, Through: 2}
	later := &HistoryWork{Entries: 1, Tools: 1, Turns: []session.TurnID{"t"}, Through: 4}
	for _, test := range []struct {
		first sessionstore.Sequence
		want  *HistoryWork
	}{
		{2, first}, {3, first}, {4, nil},
		{5, later}, {6, later},
	} {
		v, err := s.InspectBefore(test.first+1, 1)
		if err != nil {
			t.Fatal(err)
		}
		got, want := v.History.WorkPrefix, test.want
		if (got == nil) != (want == nil) || got != nil && (got.Entries != want.Entries || got.Tools != want.Tools || got.Through != want.Through || !slices.Equal(got.Turns, want.Turns) || !slices.Equal(got.Reports, want.Reports)) {
			t.Fatalf("page from %d: prefix %+v, want %+v", test.first, got, want)
		}
	}
	// The record reaches the public page unchanged, for every class.
	for _, class := range []string{sessionstore.ReplyClassForward, sessionstore.ReplyClassStopMain, sessionstore.ReplyClassStopMainSub} {
		item := ProjectHistoryItem(sessionstore.Item{Sequence: 9, Kind: sessionstore.ItemHostRecord, Data: sessionstore.HostRecord{
			Version: 1, Kind: sessionstore.HostReply,
			Reply: &sessionstore.Reply{InputID: inbox.ID(fmt.Sprintf("user-%s", class)), Class: class, Text: "止めます。"},
		}})
		record, ok := item.Data.(sessionstore.HostRecord)
		if !ok || record.Kind != sessionstore.HostReply || record.Reply == nil || record.Reply.Class != class {
			t.Fatalf("class %s projected as %+v", class, item.Data)
		}
	}
}
