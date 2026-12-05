//go:build linux || darwin

package gateway

import (
	"errors"
	"io/fs"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

func TestGatewayOperationAndVersionOnSessionCommands(t *testing.T) {
	owner, client, socket, _ := fixture(t)
	ctx := bounded(t)
	for _, id := range []string{"session-one", "session-two"} {
		if _, err := client.Open(ctx, host.Create, session.ID(id)); err != nil {
			t.Fatal(err)
		}
	}
	s, err := owner.Attach("session-one")
	if err != nil {
		t.Fatal(err)
	}
	const id operation.ID = "value-one"
	receipt, err := s.SubmitOperation(ctx, s.Generation, "input-one", id, "Value", operation.Spec{
		Type: operation.TypeValue, Version: operation.VersionValue, State: []byte(`{"result":"one"}`),
	})
	if err != nil || receipt.Sequence == 0 {
		t.Fatal(receipt, err)
	}
	commandsSocket := filepath.Join(filepath.Dir(socket), "commands.sock")
	commands, err := StartSessionCommands(ctx, commandsSocket, Config{Host: owner})
	if err != nil {
		t.Fatal(err)
	}
	defer commands.Close()
	child := NewClient(commandsSocket)
	defer child.Close()
	for _, c := range []*Client{client, child} {
		v, err := c.Version(ctx, s.ID)
		if err != nil || v.Generation != s.Generation {
			t.Fatal(v, err)
		}
		op, err := c.Operation(ctx, s.ID, id)
		if err != nil || op.ID != id || op.Type != operation.TypeValue {
			t.Fatal(op, err)
		}
		op.State[0] = '['
		fresh, err := c.Operation(ctx, s.ID, id)
		if err != nil || reflect.DeepEqual(fresh.State, op.State) || !fresh.State.IsValid() {
			t.Fatal(fresh, err)
		}
		if _, err = c.Operation(ctx, s.ID, "missing"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("missing Operation: %v", err)
		}
		if _, err = c.Operation(ctx, "session-two", id); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("foreign Operation: %v", err)
		}
	}
	if _, err := child.Open(ctx, host.Create, "must-not-create"); err == nil {
		t.Fatal("read-only child gateway created a Session")
	}
}
