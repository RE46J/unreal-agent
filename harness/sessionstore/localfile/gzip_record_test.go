package localfile

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestArchiveOrdinaryGzip(t *testing.T) {
	cli, err := exec.LookPath("gzip")
	if err != nil {
		t.Skip("gzip command unavailable")
	}
	ctx := t.Context()
	s, entry, _ := archiveFixture(t)
	id := entry.ChildID
	mustCheckpoint(t, s.AppendHostRecord(ctx, id, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", Subscription: []llm.SubscriptionUsage{{Window: "five_hour", UsedPercent: new(30.0)}}}}))
	mustCheckpoint(t, s.AppendInput(ctx, id, inbox.Input{ID: "long", Kind: inbox.InputExternal, Payload: []byte(`"` + strings.Repeat("日本語", 40000) + `"`)}))
	original, err := s.readRecord(id)
	mustCheckpoint(t, err)
	snap, items, _, err := s.ReadSnapshot(ctx, id)
	mustCheckpoint(t, err)
	moved, err := s.ArchiveChild(ctx, entry)
	mustCheckpoint(t, err)
	if !moved {
		t.Fatal("not archived")
	}
	path := s.archivedRecordPath(entry)
	type projection struct {
		Usage        []UsageRecord
		Subscription []sessionstore.Item
		Analysis     []sessionstore.Item
		Offsets      []int64
	}
	var cursor UsageCursor
	var sub SubscriptionCursor
	var analysis analysisReplayFixture
	read := func() projection {
		t.Helper()
		var v projection
		cursor, _, err = s.ReadUsage(ctx, id, cursor, nil, func(r UsageRecord) { v.Usage = append(v.Usage, r) })
		mustCheckpoint(t, err)
		_, _, err = s.ReadSubscription(ctx, id, &sub, func() {}, func(i sessionstore.Item) { v.Subscription = append(v.Subscription, i) }, func(operation.Operation) {})
		mustCheckpoint(t, err)
		mustCheckpoint(t, analysis.read(ctx, s, id))
		v.Analysis, v.Offsets = analysis.items, analysis.offsets
		return v
	}
	before := read()
	if len(before.Usage) == 0 || len(before.Subscription) == 0 {
		t.Fatal("missing fixture usage")
	}
	if out, err := exec.Command(cli, "--", path).CombinedOutput(); err != nil {
		t.Fatalf("gzip: %s %v", out, err)
	}
	if got := read(); !reflect.DeepEqual(before, got) {
		t.Fatal("different projections or offsets")
	}
	end, ok, err := s.ArchivedAnalysisEnd(entry, &analysis.cursor)
	if err != nil || !ok || !end.Gzip {
		t.Fatal(end, ok, err)
	}
	if got, ok, err := s.ArchivedUsageEnd(entry, cursor); err != nil || !ok || !end.Equal(got) {
		t.Fatal(got, ok, err)
	}
	if got, ok, err := s.ArchivedSubscriptionEnd(entry, &sub); err != nil || !ok || !end.Equal(got) {
		t.Fatal(got, ok, err)
	}
	if _, err = s.ReplayUsage(ctx, id, cursor, func(UsageRecord) {}); err != nil {
		t.Fatal(err)
	}
	var sealed AnalysisCursor
	if ok, err = s.ResumeArchivedAnalysis(entry, &sealed, end, analysis.cursor.facts); err != nil || !ok {
		t.Fatal(ok, err)
	}
	mustCheckpoint(t, s.ReadAnalysis(ctx, id, &sealed, nil, nil, nil))
	if sealed.LastReadBytes() != 0 {
		t.Fatal("replayed sealed analysis")
	}
	if cursor, ok, err = s.ResumeArchivedUsage(entry, end); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, n, err := s.ReadUsage(ctx, id, cursor, nil, nil); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if ok, err = s.ResumeArchivedSubscription(entry, &sub, end); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if n, changed, err := s.ReadSubscription(ctx, id, &sub, nil, nil, nil); err != nil || changed || n != 0 {
		t.Fatal(n, err)
	}
	got, _, prefix, err := s.ReadStoppedHistory(ctx, snap, int64(len(original)))
	mustCheckpoint(t, err)
	defer prefix.Close()
	page, err := prefix.Items(ctx, 0, 100)
	mustCheckpoint(t, err)
	if !reflect.DeepEqual(got, items) || !reflect.DeepEqual(page.Items, items) {
		t.Fatal("stopped history changed")
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("read materialized plain log", err)
	}
	mustCheckpoint(t, s.AppendInput(ctx, id, inbox.Input{ID: "next", Kind: inbox.InputExternal, Payload: []byte(`"again"`)}))
	now, err := os.ReadFile(path)
	mustCheckpoint(t, err)
	if !bytes.HasPrefix(now, original) || len(now) == len(original) {
		t.Fatal("append lost prefix")
	}
	if _, err := os.Stat(path + ".gz"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("stale gzip after append", err)
	}
	page, err = prefix.Items(ctx, 0, 100)
	mustCheckpoint(t, err)
	if !reflect.DeepEqual(page.Items, items) {
		t.Fatal("old descriptor changed across restore")
	}
}

func TestArchiveGzipMembersAndDamage(t *testing.T) {
	s, e, raw := archiveFixture(t)
	_, err := s.ArchiveChild(t.Context(), e)
	mustCheckpoint(t, err)
	base := s.archivedRecordPath(e)
	var stream bytes.Buffer
	for _, part := range [][]byte{raw[:12], raw[12:90], raw[90:]} {
		z := gzip.NewWriter(&stream)
		_, err := z.Write(part)
		mustCheckpoint(t, err)
		mustCheckpoint(t, z.Close())
	}
	mustCheckpoint(t, os.WriteFile(base+".gz", stream.Bytes(), 0600))
	mustCheckpoint(t, os.Remove(base))
	for range 2 {
		q, err := s.OpenRecordQuery(t.Context(), e.ChildID)
		mustCheckpoint(t, err)
		_, line, err := q.Item(1)
		mustCheckpoint(t, err)
		if !bytes.Contains(line, []byte("preserve every byte")) {
			t.Fatal("missing item")
		}
		if len(q.file.(*gzipRecord).members) != 3 {
			t.Fatal("missing gzip boundaries")
		}
		mustCheckpoint(t, q.Close())
	}
	got, err := s.readRecord(e.ChildID)
	mustCheckpoint(t, err)
	if !bytes.Equal(raw, got) {
		t.Fatal("torn JSONL tail changed")
	}
	bad := bytes.Clone(stream.Bytes())
	bad[len(bad)-8] ^= 1
	for _, data := range [][]byte{bad, stream.Bytes()[:stream.Len()-1], []byte("not gzip"), nil} {
		mustCheckpoint(t, os.WriteFile(base+".gz", data, 0600))
		if _, err = s.OpenRecordQuery(t.Context(), e.ChildID); err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("ignored gzip damage (%d B): %v", len(data), err)
		}
		if _, _, err = s.ReadUsage(t.Context(), e.ChildID, UsageCursor{}, nil, func(UsageRecord) {}); err == nil {
			t.Fatal("usage missed damage")
		}
	}
}
