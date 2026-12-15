package localfile

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
)

func TestConvertArchiveRoundTrip(t *testing.T) {
	s, e, raw := archiveFixture(t)
	ctx := t.Context()
	if ok, err := s.ArchiveChild(ctx, e); err != nil || !ok {
		t.Fatal(ok, err)
	}
	path := s.archivedRecordPath(e)
	raw = append(raw, bytes.Repeat([]byte{0xff, 1, 0, 'z'}, archiveMemberSize/2)...)
	mustCheckpoint(t, os.WriteFile(path, raw, 0600))
	old, err := s.OpenRecord(e.ChildID)
	mustCheckpoint(t, err)
	defer old.Close()
	change := func(compress, expect bool) {
		t.Helper()
		var reports []ArchiveConversion
		mustCheckpoint(t, s.ConvertArchives(ctx, compress, 0, func(r ArchiveConversion) { reports = append(reports, r) }))
		if len(reports) != 1 || reports[0].Changed != expect || reports[0].Err != nil {
			t.Fatal(reports)
		}
		got, err := s.readRecord(e.ChildID)
		mustCheckpoint(t, err)
		if !bytes.Equal(got, raw) {
			t.Fatal("changed evidence")
		}
	}
	change(true, true)
	change(true, false)
	if _, err = os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("plain copy remained", err)
	}
	f, err := os.Open(path + ".gz")
	mustCheckpoint(t, err)
	defer f.Close()
	z, err := gzip.NewReader(f)
	mustCheckpoint(t, err)
	decoded, err := io.ReadAll(z)
	mustCheckpoint(t, err)
	mustCheckpoint(t, z.Close())
	if !bytes.Equal(decoded, raw) {
		t.Fatal("not standard gzip")
	}
	gz, err := s.OpenRecord(e.ChildID)
	mustCheckpoint(t, err)
	defer gz.Close()
	d, err := io.ReadAll(gz)
	mustCheckpoint(t, err)
	if !bytes.Equal(d, raw) || len(gz.(*gzipRecord).members) != 3 {
		t.Fatal("member boundaries")
	}
	change(false, true)
	change(false, false)
	if _, err = os.Stat(path + ".gz"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("gzip copy remained", err)
	}
	d, err = io.ReadAll(old)
	mustCheckpoint(t, err)
	if !bytes.Equal(d, raw) {
		t.Fatal("pinned plain inode changed")
	}
	for _, offset := range []int64{archiveMemberSize * 2, archiveMemberSize - 10, 10, archiveMemberSize + 99} {
		b := make([]byte, 22)
		_, err = gz.ReadAt(b, offset)
		mustCheckpoint(t, err)
		if !bytes.Equal(b, raw[offset:offset+int64(len(b))]) {
			t.Fatal("pinned gzip changed", offset)
		}
	}
}

func TestArchiveConversionRecovery(t *testing.T) {
	for _, compress := range []bool{true, false} {
		s, e, raw := archiveFixture(t)
		ctx := t.Context()
		_, err := s.ArchiveChild(ctx, e)
		mustCheckpoint(t, err)
		p := s.archivedRecordPath(e)
		mustCheckpoint(t, s.CompressArchive(ctx, e.ChildID))
		// Death just after durable publication and before either source removal.
		mustCheckpoint(t, os.WriteFile(p, raw, 0600))
		mustCheckpoint(t, os.WriteFile(p+".convert.tmp", []byte("partial"), 0600))
		mustCheckpoint(t, s.ConvertArchives(ctx, compress, 0, nil))
		for path, want := range map[string]bool{p: !compress, p + ".gz": compress, p + ".convert.tmp": false} {
			if _, err := os.Stat(path); (err == nil) != want {
				t.Fatal(path, err)
			}
		}
		got, err := s.readRecord(e.ChildID)
		mustCheckpoint(t, err)
		if !bytes.Equal(got, raw) {
			t.Fatal("recovery changed log")
		}
		// A conflicting pair must be preserved and reported, in either direction.
		mustCheckpoint(t, s.CompressArchive(ctx, e.ChildID))
		mustCheckpoint(t, os.WriteFile(p, []byte("other"), 0600))
		if err = s.ConvertArchives(ctx, compress, 0, nil); err == nil {
			t.Fatal("conflicting pair accepted")
		}
		for _, path := range []string{p, p + ".gz"} {
			if _, err = os.Stat(path); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestArchiveConversionDoesNotImpersonateWriter(t *testing.T) {
	s, e, _ := archiveFixture(t)
	ctx := t.Context()
	moved, err := s.ArchiveChild(ctx, e)
	mustCheckpoint(t, err)
	if !moved {
		t.Fatal("child still live")
	}
	// Recovery uses ErrWriterOwned as evidence of a surviving executor.
	// A converter may yield to it but must never look like an executor.
	stop := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				result <- nil
				return
			default:
			}
			lease, err := s.AcquireWriter(e.ChildID)
			if err != nil {
				result <- err
				return
			}
			lease.Close()
		}
	}()
	defer func() {
		close(stop)
		mustCheckpoint(t, <-result)
	}()
	for i := range 20 {
		mustCheckpoint(t, s.ConvertArchives(ctx, i%2 == 0, 0, nil))
	}
}

func TestArchiveConversionSkipsWriterAndInterrupts(t *testing.T) {
	s, e, raw := archiveFixture(t)
	ctx := t.Context()
	id := e.ChildID
	mustCheckpoint(t, s.ConvertArchives(ctx, true, 0, func(ArchiveConversion) { t.Error("visited live session") }))
	_, err := s.ArchiveChild(ctx, e)
	mustCheckpoint(t, err)
	p := s.archivedRecordPath(e)
	lease, err := s.AcquireWriter(id)
	mustCheckpoint(t, err)
	if err = s.CompressArchive(ctx, id); !errors.Is(err, ErrWriterOwned) {
		t.Fatal("writer not protected", err)
	}
	mustCheckpoint(t, lease.Close())
	// Stop while reading the first member at a deliberately low rate. A
	// competing Host can acquire its lease during this pass and append.
	slow, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- s.ConvertArchives(slow, true, 0.000001, nil) }()
	limit := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(p + ".convert.tmp"); err == nil {
			break
		}
		select {
		case <-limit:
			t.Fatal("conversion did not start")
		case <-time.After(time.Millisecond):
		}
	}
	lease, err = s.AcquireWriter(id)
	mustCheckpoint(t, err)
	defer lease.Close()
	got, err := s.readRecord(id)
	mustCheckpoint(t, err)
	if !bytes.Equal(got, raw) {
		t.Fatal("lost raw bytes")
	}
	mustCheckpoint(t, s.AppendInput(ctx, id, inbox.Input{ID: "again", Kind: inbox.InputExternal, Payload: []byte(`"new work"`)}))
	before, err := s.readRecord(id)
	mustCheckpoint(t, err)
	mustCheckpoint(t, lease.Close())
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal("cancel lost", err)
	}
	if _, err := os.Stat(p + ".gz"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("partial published", err)
	}
	mustCheckpoint(t, s.ConvertArchives(ctx, true, 0, nil))
	got, err = s.readRecord(id)
	mustCheckpoint(t, err)
	if !bytes.Equal(got, before) {
		t.Fatal("retry lost continuation")
	}
}
