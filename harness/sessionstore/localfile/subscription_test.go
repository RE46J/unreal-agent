package localfile

import (
	"os"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestReadSubscriptionRejectsUninitializedRemoteCheckpoint(t *testing.T) {
	store, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id session.ID = "uninitialized-remote"
	if _, err := store.Create(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	var cursor SubscriptionCursor
	decoded := 0
	read := func() (int64, bool, error) {
		t.Helper()
		return store.ReadSubscription(t.Context(), id, &cursor, func() {}, func(sessionstore.Item) {}, func(operation.Operation) { decoded++ })
	}
	if _, _, err := read(); err != nil {
		t.Fatal(err)
	}
	line, err := encodeRecord(recordOperation, operationRecord{Operation: operation.Operation{
		ID: "never-initialized", Type: operation.TypeRemoteJob, Version: operation.VersionRemoteJob, Status: operation.StatusReady,
	}})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(store.sessionPath(id), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(line)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	if n, changed, err := read(); !changed || n != int64(len(line)) || err == nil || !strings.Contains(err.Error(), "inconsistent remote Operation") || decoded != 0 {
		t.Fatalf("uninitialized checkpoint accepted: bytes=%d changed=%t decoded=%d err=%v", n, changed, decoded, err)
	}
	if n, changed, err := read(); changed || n != 0 || err == nil || decoded != 0 {
		t.Fatalf("unchanged malformed suffix re-read: bytes=%d changed=%t decoded=%d err=%v", n, changed, decoded, err)
	}
}
