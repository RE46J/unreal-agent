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
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// The footer's spend and subscription readers keep their own summaries
// beside an archived record, and resume sealed cursors at its end.
func TestArchivedFooterSummariesAndSealedCursors(t *testing.T) {
	ctx := t.Context()
	s, err := New(t.TempDir())
	mustCheckpoint(t, err)
	const id session.ID = "footer-summary"
	_, err = s.Create(ctx, id)
	mustCheckpoint(t, err)
	appendInput := func(key string) {
		t.Helper()
		mustCheckpoint(t, s.AppendInput(ctx, id, inbox.Input{ID: inbox.ID(key), Kind: inbox.InputExternal, Payload: []byte(`"` + key + `"`)}))
	}
	appendInput("first")
	// A window that both readers visit.
	mustCheckpoint(t, s.AppendHostRecord(ctx, id, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{
		Kind: llm.ActivitySubscriptionUsage, Provider: "claude", Subscription: []llm.SubscriptionUsage{{Window: "five_hour", UsedPercent: new(30.0)}}}}))
	var usage UsageCursor
	usageRows, usageResets := 0, 0
	readUsage := func() int64 {
		t.Helper()
		next, read, err := s.ReadUsage(ctx, id, usage, func() { usageResets++ }, func(UsageRecord) { usageRows++ })
		mustCheckpoint(t, err)
		usage = next
		return read
	}
	var subscription SubscriptionCursor
	subscriptionItems, subscriptionResets := 0, 0
	readSubscription := func() (int64, bool, error) {
		t.Helper()
		return s.ReadSubscription(ctx, id, &subscription, func() { subscriptionResets++ }, func(sessionstore.Item) { subscriptionItems++ }, func(operation.Operation) {})
	}
	readUsage()
	_, _, err = readSubscription()
	mustCheckpoint(t, err)
	if usage.Archived() || subscription.Archived() {
		t.Fatal("live record resolved as archived")
	}

	// A live record keeps no summary and has no archived end.
	entry := ArchiveEntry{ChildID: id, ParentID: "parent", OperationID: "start", Status: operation.StatusCompleted}
	if err := s.WriteArchivedSpend(entry, []byte(`{}`)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("spend summary written beside a live record: %v", err)
	}
	if err := s.WriteArchivedSubscription(entry, []byte(`{}`)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("subscription summary written beside a live record: %v", err)
	}
	if _, ok, err := s.ArchivedUsageEnd(entry, usage); ok || err != nil {
		t.Fatalf("live record has an archived usage end: %t %v", ok, err)
	}
	if _, ok, err := s.ArchivedSubscriptionEnd(entry, &subscription); ok || err != nil {
		t.Fatalf("live record has an archived subscription end: %t %v", ok, err)
	}
	if moved, err := s.ArchiveChild(ctx, entry); err != nil || !moved {
		t.Fatal(moved, err)
	}
	entry, err = s.ArchiveIndex(id)
	mustCheckpoint(t, err)

	// The next check of the moved record reads nothing and resolves the
	// archive; the cursors have read the archived record through its end.
	if read := readUsage(); read != 0 || !usage.Archived() {
		t.Fatalf("usage check after the move: %d B, archived %t", read, usage.Archived())
	}
	if read, changed, err := readSubscription(); read != 0 || changed || err != nil || !subscription.Archived() {
		t.Fatalf("subscription check after the move: %d B, changed %t, %v, archived %t", read, changed, err, subscription.Archived())
	}
	path, err := s.ResolveSessionPath(id)
	mustCheckpoint(t, err)
	info, err := os.Stat(path)
	mustCheckpoint(t, err)
	end, ok, err := s.ArchivedUsageEnd(entry, usage)
	if err != nil || !ok || end.Size != info.Size() || !end.ModTime.Equal(info.ModTime()) {
		t.Fatalf("archived usage end %+v %t %v, record %d B %s", end, ok, err, info.Size(), info.ModTime())
	}
	if got, ok, err := s.ArchivedSubscriptionEnd(entry, &subscription); err != nil || !ok || !got.Equal(end) {
		t.Fatalf("archived subscription end %+v %t %v, want %+v", got, ok, err, end)
	}

	// Each reader replaces its own file through a temporary file, beside
	// the analysis summary, which it does not touch.
	mustCheckpoint(t, s.WriteArchivedAnalysis(entry, []byte(`{"analysis":1}`)))
	for _, data := range []string{`{"first":1}`, `{"second":2}`} {
		mustCheckpoint(t, s.WriteArchivedSpend(entry, []byte(data+"spend")))
		mustCheckpoint(t, s.WriteArchivedSubscription(entry, []byte(data+"subscription")))
		if got, err := s.ReadArchivedSpend(entry); err != nil || string(got) != data+"spend" {
			t.Fatalf("spend summary %q, %v", got, err)
		}
		if got, err := s.ReadArchivedSubscription(entry); err != nil || string(got) != data+"subscription" {
			t.Fatalf("subscription summary %q, %v", got, err)
		}
	}
	if got, err := s.ReadArchivedAnalysis(entry); err != nil || string(got) != `{"analysis":1}` {
		t.Fatalf("analysis summary %q, %v", got, err)
	}
	names, err := os.ReadDir(filepath.Dir(path))
	mustCheckpoint(t, err)
	var files []string
	for _, name := range names {
		if !strings.HasSuffix(name.Name(), ".lock") {
			files = append(files, name.Name())
		}
	}
	if want := []string{string(id) + ".analysis.json", string(id) + ".session.jsonl", string(id) + ".spend.json", string(id) + ".subscription.json"}; strings.Join(files, " ") != strings.Join(want, " ") {
		t.Fatalf("files beside the record: %v, want %v", files, want)
	}
	pending := entry
	pending.Pending = true
	if _, err := s.ReadArchivedSpend(pending); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("pending spend summary read: %v", err)
	}
	if err := s.WriteArchivedSubscription(pending, []byte(`{}`)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("pending subscription summary written: %v", err)
	}

	// Sealed cursors resume only at the end of the unchanged record.
	for _, other := range []ArchivedAnalysisEnd{{Size: end.Size + 1, ModTime: end.ModTime}, {Size: end.Size, ModTime: end.ModTime.Add(time.Second)}} {
		if _, ok, err := s.ResumeArchivedUsage(entry, other); ok || err != nil {
			t.Fatalf("usage resumed at %+v: %t %v", other, ok, err)
		}
		if ok, err := s.ResumeArchivedSubscription(entry, &subscription, other); ok || err != nil {
			t.Fatalf("subscription resumed at %+v: %t %v", other, ok, err)
		}
	}
	usage, ok, err = s.ResumeArchivedUsage(entry, end)
	if !ok || err != nil || !usage.Archived() {
		t.Fatalf("usage resume: %t %v", ok, err)
	}
	if ok, err := s.ResumeArchivedSubscription(entry, &subscription, end); !ok || err != nil || !subscription.Archived() {
		t.Fatalf("subscription resume: %t %v", ok, err)
	}
	if _, ok, err := s.ArchivedUsageEnd(entry, usage); ok || err != nil {
		t.Fatalf("resumed usage cursor is not a replay: %t %v", ok, err)
	}
	if _, ok, err := s.ArchivedSubscriptionEnd(entry, &subscription); ok || err != nil {
		t.Fatalf("resumed subscription cursor is not a replay: %t %v", ok, err)
	}
	usageRows, usageResets, subscriptionItems, subscriptionResets = 0, 0, 0, 0
	for range 2 {
		read := readUsage()
		sread, changed, err := readSubscription()
		mustCheckpoint(t, err)
		if read != 0 || sread != 0 || changed || usageRows != 0 || usageResets != 0 || subscriptionItems != 0 || subscriptionResets != 0 {
			t.Fatalf("unchanged record was read: usage %d B %d rows %d resets, subscription %d B %t %d items %d resets",
				read, usageRows, usageResets, sread, changed, subscriptionItems, subscriptionResets)
		}
	}

	// Any change reads the record again from its header.
	mustCheckpoint(t, os.Chtimes(path, time.Time{}, end.ModTime.Add(time.Second)))
	read := readUsage()
	sread, changed, err := readSubscription()
	mustCheckpoint(t, err)
	if read == 0 || usageResets != 1 || usageRows != 1 || sread == 0 || !changed || subscriptionResets != 1 || subscriptionItems != 1 {
		t.Fatalf("touched record: usage %d B %d rows %d resets, subscription %d B %t %d items %d resets",
			read, usageRows, usageResets, sread, changed, subscriptionItems, subscriptionResets)
	}
	if _, ok, err := s.ArchivedUsageEnd(entry, usage); !ok || err != nil {
		t.Fatalf("usage end after the replay: %t %v", ok, err)
	}

	// A torn tail or a malformed record leaves no end to summarize.
	for _, tail := range []string{`{"type":`, "\nnot a record\n"} {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		mustCheckpoint(t, err)
		_, err = f.WriteString(tail)
		mustCheckpoint(t, errors.Join(err, f.Close()))
		next, _, _ := s.ReadUsage(ctx, id, usage, func() {}, func(UsageRecord) {})
		usage = next
		readSubscription()
		if _, ok, err := s.ArchivedUsageEnd(entry, usage); ok || err != nil {
			t.Fatalf("usage end with tail %q: %t %v", tail, ok, err)
		}
		if _, ok, err := s.ArchivedSubscriptionEnd(entry, &subscription); ok || err != nil {
			t.Fatalf("subscription end with tail %q: %t %v", tail, ok, err)
		}
	}
}
