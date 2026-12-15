package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/terminaltext"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// A reply record shows in the conversation as the agent's statement, and
// /copy all carries it as Agent text, in canonical order.
func TestReplyRecordShowsInChatAndCopyAll(t *testing.T) {
	for _, class := range []string{sessionstore.ReplyClassAnswer, sessionstore.ReplyClassForward, sessionstore.ReplyClassStopMain, sessionstore.ReplyClassStopMainSub} {
		t.Run(class, func(t *testing.T) {
			text := "答えの本文-" + class
			item := host.HistoryItem{Sequence: 7, Kind: sessionstore.ItemHostRecord, Data: sessionstore.HostRecord{
				Version: 1, Kind: sessionstore.HostReply,
				Reply: &sessionstore.Reply{InputID: inboxIDFor(class), Class: class, Text: text, Model: "m"},
			}}
			entries := entriesFor(item)
			if len(entries) != 1 || entries[0].Role != "agent" || entries[0].Text != terminaltext.Clean(text) || entries[0].Sequence != 7 {
				t.Fatalf("entries = %+v", entries)
			}
		})
	}
	// An empty reply text shows nothing.
	empty := host.HistoryItem{Sequence: 8, Kind: sessionstore.ItemHostRecord, Data: sessionstore.HostRecord{
		Version: 1, Kind: sessionstore.HostReply,
		Reply: &sessionstore.Reply{InputID: "u", Class: sessionstore.ReplyClassAnswer},
	}}
	if got := entriesFor(empty); len(got) != 0 {
		t.Fatalf("empty reply entries = %+v", got)
	}

	f := conversationFixture("作業の答え")
	add := func(kind sessionstore.ItemKind, data any) {
		f.view.History.Items = append(f.view.History.Items, host.HistoryItem{Sequence: sessionstore.Sequence(len(f.view.History.Items) + 1), Kind: kind, Data: data})
	}
	add(sessionstore.ItemHostRecord, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostReply, Reply: &sessionstore.Reply{
		InputID: "user-1", Class: sessionstore.ReplyClassAnswer, Text: "答える道の答え",
	}})
	add(sessionstore.ItemTurn, session.Turn{ID: "turn-late", Type: session.TurnRegular})
	add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: "turn-late", Response: llm.Response{Output: []llm.Item{
		{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "後の作業の答え"}},
	}}})
	choices, err := CopyChoices(t.Context(), f, "s", throughHistory(f))
	if err != nil {
		t.Fatal(err)
	}
	var labels []string
	for _, c := range choices {
		labels = append(labels, c.Role+": "+c.Preview)
	}
	want := []string{"Agent: 後の作業の答え", "Agent: 答える道の答え", "Agent: 作業の答え", "You: public user input"}
	if fmt.Sprint(labels) != fmt.Sprint(want) {
		t.Fatalf("choices = %q, want %q", labels, want)
	}
	p := copyPicker(choices)
	p.Selection = 0
	p.toggleCopy()
	all, err := CopyMessagesText(t.Context(), f, "s", p.copySelection())
	if err != nil {
		t.Fatal(err)
	}
	wantAll := "## You\n\npublic user input\n\n## Agent\n\n作業の答え\n\n## Agent\n\n答える道の答え\n\n## Agent\n\n後の作業の答え"
	if all != wantAll {
		t.Fatalf("copy all = %q, want %q", all, wantAll)
	}
	if strings.Contains(all, "user-1") {
		t.Fatal("copy all leaked the answered input ID")
	}
	// The single-message picker lists the reply as an Agent choice too.
	single, err := CopyMessagesText(t.Context(), f, "s", []MessageChoice{{Sequence: 4, Part: 0, Role: "Agent"}})
	if err != nil || single != "答える道の答え" {
		t.Fatalf("single reply copy = %q, %v", single, err)
	}
}

func inboxIDFor(class string) inbox.ID { return inbox.ID("user-" + class) }
