//go:build linux || darwin

package gateway

import (
	"encoding/json/v2"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

// A child's shell reads its own Session with the state and record commands
// through the child's socket, which serves only the Sessions of its Host.
func TestSessionCommandsServeStateAndRecordCommands(t *testing.T) {
	owner, client, socket, _ := fixture(t)
	ctx := bounded(t)
	for _, id := range []session.ID{"child-one", "other-session"} {
		if _, err := client.Open(ctx, host.Create, id); err != nil {
			t.Fatal(err)
		}
	}
	s, err := owner.Attach("child-one")
	if err != nil {
		t.Fatal(err)
	}
	const evidence = "evidence the child lost in a rebuilt window"
	payload, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := s.Submit(ctx, s.Generation, inbox.Input{ID: "evidence", Kind: inbox.InputExternal, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	source := record.Input(string(s.ID), uint64(receipt.Sequence), record.UserMessage)
	commandsSocket := filepath.Join(filepath.Dir(socket), "commands.sock")
	commands, err := StartSessionCommands(ctx, commandsSocket, Config{Host: owner})
	if err != nil {
		t.Fatal(err)
	}
	defer commands.Close()
	child := NewClient(commandsSocket)
	defer child.Close()
	run := func(id session.ID, action contextstate.Action, args any) (contextstate.Result, error) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return child.ContextCommand(ctx, id, "", "read-"+string(action), contextstate.Command{Action: action, Args: raw})
	}

	shown, err := run(s.ID, contextstate.ShowRecord, contextstate.RecordSelection{Locator: source})
	if err != nil || shown.Page == nil || string(shown.Page.Bytes) != evidence {
		t.Fatalf("record show: %+v, %v", shown.Page, err)
	}
	found, err := run(s.ID, contextstate.FindRecord, contextstate.RecordSearch{Text: evidence})
	if err != nil || !slices.ContainsFunc(found.Matches, func(m record.Match) bool { return m.Locator == source }) {
		t.Fatalf("record find: %+v, %v", found.Matches, err)
	}
	state, err := run(s.ID, contextstate.Show, struct{}{})
	if err != nil || state.State == nil || state.State.Session.ID != string(s.ID) {
		t.Fatalf("state show: %+v, %v", state.State, err)
	}

	// The socket reaches no Session outside its Host, and a Session reads no
	// record outside its own lineage, even another Session of the same Host.
	if _, err = run("outside-host", contextstate.Show, struct{}{}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("state show for a Session outside the Host: %v", err)
	}
	if _, err = run(s.ID, contextstate.ShowRecord, contextstate.RecordSelection{Locator: record.Item("other-session", 1)}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("record show outside the Session's lineage: %v", err)
	}
	// A path the socket does not serve names its HTTP status.
	if _, err = child.Open(ctx, host.Create, "must-not-create"); err == nil || !strings.Contains(err.Error(), "transport_failed: HTTP 404") {
		t.Fatalf("child socket opened a Session: %v", err)
	}
}
