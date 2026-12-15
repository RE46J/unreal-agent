package tui

import (
	"encoding/json/v2"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
)

// A child's notice of work the harness already accepted does not start a
// parent turn, so the TUI must not show background work for it. An ordinary
// ended notice still does.
func TestAcceptedChildNoticeDoesNotStartABackgroundTurn(t *testing.T) {
	ended := func(accepted bool) Entry {
		payload, err := json.Marshal(inbox.PeerMessage{Version: 1, Sender: "child", Target: "s", Handle: "h", Kind: "ended", AutoAccepted: accepted, Text: "done"})
		if err != nil {
			t.Fatal(err)
		}
		entries := projectEntries(host.HistoryItem{Sequence: 1, Data: inbox.Input{Kind: inbox.InputPeer, Payload: payload}}, nil)
		if len(entries) != 1 {
			t.Fatalf("peer input projected to %d entries", len(entries))
		}
		return entries[0]
	}
	quiet := ended(true)
	if quiet.PeerQuiet != true || quiet.PeerKind != "ended" || quiet.PeerID != "child" || quiet.Text != "done" {
		t.Fatalf("accepted notice lost its kind or display: %+v", quiet)
	}
	s := idleSnapshot()
	s.Entries = []Entry{{Role: "agent", Text: "子に渡しました。"}, quiet}
	if backgroundTurn(s) {
		t.Fatal("an accepted notice started a background turn")
	}
	loud := ended(false)
	if loud.PeerQuiet {
		t.Fatal("an ordinary ended notice was marked quiet")
	}
	s.Entries = []Entry{{Role: "agent", Text: "子に渡しました。"}, loud}
	if !backgroundTurn(s) {
		t.Fatal("an ordinary ended notice no longer starts a background turn")
	}
	s.Entries = []Entry{loud, {Role: "peer", PeerID: "child", PeerKind: "progress", Text: "halfway"}}
	if !backgroundTurn(s) {
		t.Fatal("progress stopped counting as before")
	}
}
