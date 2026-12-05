package localfile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestArchivedAnalysisSummaryAndSealedCursor(t *testing.T) {
	ctx := t.Context()
	s, err := New(t.TempDir())
	mustCheckpoint(t, err)
	const id session.ID = "analysis-summary"
	_, err = s.Create(ctx, id)
	mustCheckpoint(t, err)
	appendInput := func(key string) {
		t.Helper()
		mustCheckpoint(t, s.AppendInput(ctx, id, inbox.Input{ID: inbox.ID(key), Kind: inbox.InputExternal, Payload: []byte(`"` + key + `"`)}))
	}
	appendInput("first")
	var r analysisReplayFixture
	mustCheckpoint(t, r.read(ctx, s, id))

	// A live record keeps no summary.
	entry := ArchiveEntry{ChildID: id, ParentID: "parent", OperationID: "start", Status: operation.StatusCompleted}
	if err := s.WriteArchivedAnalysis(entry, []byte(`{}`)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("summary written beside a live record: %v", err)
	}
	if _, ok, err := s.ArchivedAnalysisEnd(entry, &r.cursor); ok || err != nil {
		t.Fatalf("live record has an archived end: %t %v", ok, err)
	}
	if moved, err := s.ArchiveChild(ctx, entry); err != nil || !moved {
		t.Fatal(moved, err)
	}
	entry, err = s.ArchiveIndex(id)
	mustCheckpoint(t, err)
	// The cursor last read the live path; its end is the archived record's
	// only after a read resolves the archive.
	if _, ok, err := s.ArchivedAnalysisEnd(entry, &r.cursor); ok || err != nil {
		t.Fatalf("end before the cursor reached the archive: %t %v", ok, err)
	}
	mustCheckpoint(t, r.read(ctx, s, id))
	path, err := s.ResolveSessionPath(id)
	mustCheckpoint(t, err)
	info, err := os.Stat(path)
	mustCheckpoint(t, err)
	end, ok, err := s.ArchivedAnalysisEnd(entry, &r.cursor)
	if err != nil || !ok || end.Size != info.Size() || !end.ModTime.Equal(info.ModTime()) {
		t.Fatalf("archived end %+v %t %v, record %d B %s", end, ok, err, info.Size(), info.ModTime())
	}

	// The summary is replaced through a temporary file beside the record,
	// and a pending index neither reads nor writes it.
	for _, data := range []string{`{"first":1}`, `{"second":2}`} {
		mustCheckpoint(t, s.WriteArchivedAnalysis(entry, []byte(data)))
		if got, err := s.ReadArchivedAnalysis(entry); err != nil || string(got) != data {
			t.Fatalf("summary %q, %v; want %q", got, err, data)
		}
	}
	names, err := os.ReadDir(filepath.Dir(path))
	mustCheckpoint(t, err)
	for _, name := range names {
		if strings.HasSuffix(name.Name(), ".tmp") {
			t.Fatalf("temporary summary left: %s", name.Name())
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), string(id)+".analysis.json")); err != nil {
		t.Fatal(err)
	}
	pending := entry
	pending.Pending = true
	if _, err := s.ReadArchivedAnalysis(pending); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("pending summary read: %v", err)
	}
	if err := s.WriteArchivedAnalysis(pending, []byte(`{}`)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("pending summary written: %v", err)
	}

	// A cursor resumed at the end of the unchanged record does not read it.
	facts := r.cursor.facts
	var c AnalysisCursor
	if ok, err := s.ResumeArchivedAnalysis(entry, &c, ArchivedAnalysisEnd{Size: end.Size + 1, ModTime: end.ModTime}, facts); ok || err != nil {
		t.Fatalf("resumed at another size: %t %v", ok, err)
	}
	if ok, err := s.ResumeArchivedAnalysis(entry, &c, ArchivedAnalysisEnd{Size: end.Size, ModTime: end.ModTime.Add(time.Second)}, facts); ok || err != nil {
		t.Fatalf("resumed at another time: %t %v", ok, err)
	}
	if ok, err := s.ResumeArchivedAnalysis(entry, &c, end, facts); !ok || err != nil {
		t.Fatalf("resume: %t %v", ok, err)
	}
	if got := c.ContextFacts(); got == nil || got.Through != facts.Through || len(got.Rows) != len(facts.Rows) {
		t.Fatalf("resumed facts %+v, want %+v", got, facts)
	}
	if _, err := s.ReadAnalysisItem(ctx, id, &c, r.offsets[0]); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("resumed cursor read an item: %v", err)
	}
	if _, ok, err := s.ArchivedAnalysisEnd(entry, &c); ok || err != nil {
		t.Fatalf("resumed cursor is not a replay: %t %v", ok, err)
	}
	resets, items := 0, 0
	read := func() {
		t.Helper()
		mustCheckpoint(t, s.ReadAnalysis(ctx, id, &c, func(session.Session) { resets++ }, func(sessionstore.Item, int64) { items++ }, nil))
	}
	for range 2 {
		read()
		if resets != 0 || items != 0 || c.LastReadBytes() != 0 {
			t.Fatalf("unchanged record was read: resets=%d items=%d bytes=%d", resets, items, c.LastReadBytes())
		}
	}

	// Any change replays the record from its header; the replayed cursor
	// then follows appends as before.
	mustCheckpoint(t, os.Chtimes(path, time.Time{}, end.ModTime.Add(time.Second)))
	read()
	if resets != 1 || items != 1 || c.LastReadBytes() == 0 {
		t.Fatalf("touched record: resets=%d items=%d bytes=%d", resets, items, c.LastReadBytes())
	}
	appendInput("second")
	read()
	if resets != 1 || items != 2 {
		t.Fatalf("append after replay: resets=%d items=%d", resets, items)
	}
	next, ok, err := s.ArchivedAnalysisEnd(entry, &c)
	if !ok || err != nil || next.Size <= end.Size {
		t.Fatalf("end after replay: %+v %t %v", next, ok, err)
	}
	// A resumed cursor has no replay state to continue from: an append also
	// replays the record from its header.
	if ok, err := s.ResumeArchivedAnalysis(entry, &c, next, c.facts); !ok || err != nil {
		t.Fatalf("resume after replay: %t %v", ok, err)
	}
	appendInput("third")
	read()
	if resets != 2 || items != 5 {
		t.Fatalf("append after resume: resets=%d items=%d", resets, items)
	}
}
