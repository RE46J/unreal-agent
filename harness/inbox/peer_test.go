package inbox_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
)

// AutoAccepted belongs to an ended notice only: every other kind keeps its
// existing shape, and the flag survives a round trip.
func TestPeerMessageAutoAcceptedIsOnlyForAnEndedNotice(t *testing.T) {
	message := func(kind string) inbox.PeerMessage {
		return inbox.PeerMessage{Version: 1, Sender: "child-op", Target: "parent", Handle: "op", Kind: kind, Text: "text"}
	}
	ended := message("ended")
	ended.AutoAccepted = true
	if err := ended.Validate(); err != nil {
		t.Fatalf("auto-accepted ended notice: %v", err)
	}
	for _, kind := range []string{"message", "progress", "ready", "budget"} {
		peer := message(kind)
		peer.AutoAccepted = true
		if err := peer.Validate(); err == nil {
			t.Fatalf("%s accepted AutoAccepted", kind)
		}
	}
	plain := message("ended")
	if err := plain.Validate(); err != nil {
		t.Fatalf("ended notice without the flag: %v", err)
	}
	encoded, err := json.Marshal(ended)
	if err != nil {
		t.Fatal(err)
	}
	var round inbox.PeerMessage
	if err := json.Unmarshal(encoded, &round); err != nil {
		t.Fatal(err)
	}
	if !round.AutoAccepted || round.Kind != "ended" {
		t.Fatalf("round trip = %+v", round)
	}
	if encoded, err := json.Marshal(plain); err != nil || string(encoded) != `{"Version":1,"Sender":"child-op","Target":"parent","Handle":"op","Kind":"ended","Text":"text"}` {
		t.Fatalf("an ended notice without the flag changed shape: %s, %v", encoded, err)
	}
}
