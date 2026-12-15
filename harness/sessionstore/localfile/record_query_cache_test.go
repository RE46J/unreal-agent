package localfile

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestRecordQueryRebuildAndResume(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	s, err := New(dir)
	mustCheckpoint(t, err)
	const id session.ID = "query-index"
	_, err = s.Create(ctx, id)
	mustCheckpoint(t, err)
	path := s.sessionPath(id)
	cache := path + recordIndexSuffix
	add := func(key string) {
		t.Helper()
		mustCheckpoint(t, s.AppendInput(ctx, id, inbox.Input{ID: inbox.ID(key), Kind: inbox.InputExternal, Payload: []byte(`"private transcript"`)}))
	}
	check := func(n int) {
		t.Helper()
		reader, err := New(dir)
		mustCheckpoint(t, err)
		full, err := reader.ReadRecordLog(ctx, id)
		mustCheckpoint(t, err)
		v, err := reader.OpenRecordQuery(ctx, id)
		mustCheckpoint(t, err)
		defer v.Close()
		if len(full.Items) != n || len(v.index.Items) != n {
			t.Fatalf("items %d/%d, want %d", len(full.Items), len(v.index.Items), n)
		}
		for _, want := range full.Items {
			got, raw, err := v.Item(want.Sequence)
			if err != nil || !reflect.DeepEqual(got, want) || !bytes.Equal(raw, full.RawItem(want.Sequence)) {
				t.Fatalf("item %d differs from full replay: %+v %+v %v", want.Sequence, got, want, err)
			}
		}
	}
	read := func(path string) []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		mustCheckpoint(t, err)
		return data
	}
	add("one")
	first := read(path)
	check(1)
	old := read(cache)
	if bytes.Contains(old, []byte("private transcript")) {
		t.Fatal("sidecar retained content")
	}
	info, err := os.Stat(path)
	mustCheckpoint(t, err)
	c, d := readRecordIndex(path, id, info)
	if c == nil {
		t.Fatal("no reusable index")
	}
	if h, ok := c.history(d); !ok || h.itemSequence != 1 {
		t.Fatal("validation head cannot resume")
	}
	appendAnalysisBytes(t, path, []byte(`{"type":"item"`))
	check(1)
	add("two") // discards only the torn tail
	check(2)
	fresh := read(cache)
	corrupt := bytes.Clone(fresh)
	corrupt[len(corrupt)/2] ^= 1
	for _, data := range [][]byte{old, fresh[:len(fresh)/2], corrupt, nil} {
		mustCheckpoint(t, os.WriteFile(cache, data, 0600))
		check(2)
		if bytes.Equal(read(cache), data) {
			t.Fatal("stale sidecar not replaced")
		}
	}
	mustCheckpoint(t, os.Truncate(path, int64(len(first)))) // index ahead of the log
	check(1)
	before, err := os.Stat(path)
	mustCheckpoint(t, err)
	mustCheckpoint(t, os.WriteFile(path, bytes.Replace(first, []byte(`private transcript`), []byte(`another transcript`), 1), 0600))
	stamp := before.ModTime().Add(-time.Hour)
	mustCheckpoint(t, os.Chtimes(path, stamp, stamp))
	changed, err := os.Stat(path)
	mustCheckpoint(t, err)
	if c, _ := readRecordIndex(path, id, changed); c != nil {
		t.Fatal("accepted changed same-size file")
	}
	check(1)
	previous := read(cache)
	_, err = s.Create(ctx, id) // different inode, larger record, same Session ID
	mustCheckpoint(t, err)
	mustCheckpoint(t, s.AppendTurn(ctx, id, session.Turn{ID: "turn", Type: session.TurnRegular}))
	add("replacement")
	mustCheckpoint(t, os.WriteFile(cache, previous, 0600))
	check(2)
	// Two new generations can reuse the original inode before the next
	// query. Check invalidation even on filesystems that don't reuse it.
	for range 2 {
		_, err = s.Create(ctx, id)
		mustCheckpoint(t, err)
		if _, err := os.Stat(cache); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal("previous generation's index survived replacement", err)
		}
	}
	add("a")
	add("b")
	check(2)
	mustCheckpoint(t, os.Remove(cache))
	check(2)
	mustCheckpoint(t, os.Remove(cache))
	mustCheckpoint(t, os.Mkdir(cache, 0700)) // unwritable sidecar is not a read failure
	check(2)
}

func TestRecordQueryConcurrentPrefix(t *testing.T) {
	ctx := t.Context()
	s, err := New(t.TempDir())
	mustCheckpoint(t, err)
	const id = "concurrent-index"
	_, err = s.Create(ctx, id)
	mustCheckpoint(t, err)
	add := func(key inbox.ID) {
		t.Helper()
		mustCheckpoint(t, s.AppendInput(ctx, id, inbox.Input{ID: key, Kind: inbox.InputExternal, Payload: []byte(`"original"`)}))
	}
	add("before")
	initial, err := s.OpenRecordQuery(ctx, id)
	mustCheckpoint(t, err)
	mustCheckpoint(t, initial.Close())
	v, err := s.OpenRecordQuery(ctx, id)
	mustCheckpoint(t, err)
	defer v.Close()
	var wg sync.WaitGroup
	var count int
	mustCheckpoint(t, v.WalkItems(ctx, func(time.Time) bool { return true }, func(_ sessionstore.Item, _ []byte) error {
		count++
		if count == 1 {
			add("during")
			for range 8 {
				wg.Go(func() {
					next, err := s.OpenRecordQuery(ctx, id)
					if err != nil {
						t.Error(err)
						return
					}
					defer next.Close()
					if _, _, err := next.Item(2); err != nil {
						t.Error(err)
					}
				})
			}
			add("later")
		}
		return nil
	}))
	wg.Wait()
	if _, _, err := v.Item(2); count != 1 || !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("open prefix grew", count, err)
	}
	next, err := s.OpenRecordQuery(ctx, id)
	mustCheckpoint(t, err)
	defer next.Close()
	if len(next.index.Items) != 3 {
		t.Fatal("concurrent index publication lost tail")
	}
}
