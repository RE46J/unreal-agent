package host

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
	"golang.org/x/sys/unix"
)

func TestRecordIndexPrunesCanonicalOpens(t *testing.T) {
	ctx := permission.WithPolicy(t.Context(), permission.Unrestricted())
	store, child := childArchiveFixture(t, operation.StatusCompleted, false, false, false)
	grand := identity.ChildID(child, "grand")
	_, err := store.Create(ctx, grand)
	checkHostRestore(t, err)
	in, op := recordStart(t, child, "grand", grand)
	checkHostRestore(t, store.AppendInput(ctx, child, in))
	checkHostRestore(t, store.SaveOperation(ctx, child, op))
	checkHostRestore(t, store.AppendInput(ctx, child, input("old", "other")))
	checkHostRestore(t, store.AppendInput(ctx, grand, input("probe", "only me")))
	parent := &Session{ID: "parent", ctx: ctx, store: store}
	_, err = parent.RecordFind(ctx, record.Query{})
	checkHostRestore(t, err)
	archiveRecordChild(t, store, child, "grand")
	archiveRecordChild(t, store, parent.ID, "start")
	// Another Store has no in-memory knowledge of the tree. Observe IN_OPEN on
	// the real inodes, including both ancestors of a grandchild locator.
	path, err := store.ResolveSessionPath(parent.ID)
	checkHostRestore(t, err)
	reader, err := localfile.New(filepath.Dir(path))
	checkHostRestore(t, err)
	parent.store = reader
	watch := func(id session.ID) func() {
		path, err := reader.ResolveSessionPath(id)
		checkHostRestore(t, err)
		if _, err := os.Stat(path + ".record-index"); err != nil {
			t.Fatal(err)
		}
		fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
		checkHostRestore(t, err)
		t.Cleanup(func() { unix.Close(fd) })
		_, err = unix.InotifyAddWatch(fd, path, unix.IN_OPEN)
		checkHostRestore(t, err)
		return func() {
			t.Helper()
			var buf [4096]byte
			if _, err := unix.Read(fd, buf[:]); !errors.Is(err, unix.EAGAIN) {
				t.Fatalf("unexpected open of %s: %v", id, err)
			}
		}
	}
	noParent, noChild, noGrand := watch(parent.ID), watch(child), watch(grand)
	for _, q := range []record.Query{{From: time.Now().Add(time.Hour)}, {Kind: record.PeerMessage}, {Handle: "absent"}} {
		got, err := parent.RecordFind(ctx, q)
		if err != nil || len(got) != 0 {
			t.Fatal(q, got, err)
		}
		noParent()
		noChild()
		noGrand()
	}
	loc := record.Input(string(grand), 1, record.UserMessage)
	hits, err := parent.RecordFind(ctx, record.Query{Kind: record.UserMessage, Handle: "grand"})
	if err != nil || len(hits) != 1 || hits[0].Locator != loc {
		t.Fatal(hits, err)
	}
	page, err := parent.RecordShow(ctx, loc, 0)
	if err != nil || string(page.Bytes) != "only me" {
		t.Fatal(page, err)
	}
	noParent()
	noChild()
}

// Compare actual process reads with a large committed prefix. Include the
// sidecar and read-ahead; allow incidental reads but not a prefix rescan.
func TestRecordIndexAppendReadsOnlyTail(t *testing.T) {
	ctx := permission.WithPolicy(t.Context(), permission.Unrestricted())
	store, child := childArchiveFixture(t, operation.StatusCompleted, false, false, false)
	const size = 4 << 20
	checkHostRestore(t, store.AppendInput(ctx, child, input("big", strings.Repeat("x", size))))
	parent := &Session{ID: "parent", store: store, ctx: ctx}
	_, err := parent.RecordFind(ctx, record.Query{Kind: record.PeerMessage})
	checkHostRestore(t, err)
	rchar := func() int64 {
		raw, err := os.ReadFile("/proc/self/io")
		checkHostRestore(t, err)
		var n int64
		_, err = fmt.Sscanf(string(raw), "rchar: %d", &n)
		checkHostRestore(t, err)
		return n
	}
	for _, phase := range []string{"live", "archive"} {
		if phase == "archive" {
			archiveRecordChild(t, store, parent.ID, "start")
		}
		seq, err := store.AppendInputRecorded(ctx, child, input(phase, phase))
		checkHostRestore(t, err)
		loc := record.Input(string(child), uint64(seq), record.UserMessage)
		before := rchar()
		page, err := parent.RecordShow(ctx, loc, 0)
		read := rchar() - before
		if err != nil || string(page.Bytes) != phase || read >= size {
			t.Fatalf("%s: read %d bytes, page %q err=%v", phase, read, page.Bytes, err)
		}
		t.Logf("%s: %d bytes read for tail after %d-byte input", phase, read, size)
	}
}
