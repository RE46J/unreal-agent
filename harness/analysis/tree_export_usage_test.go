package analysis

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestTreeReaderRestoresExportUsageFromCanonicalOffset(t *testing.T) {
	const root session.ID = "root"
	dir := t.TempDir()
	at := time.Unix(1800000000, 0).UTC()
	path := filepath.Join(dir, "root.session.jsonl")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	write := func(kind string, data any) {
		t.Helper()
		line, err := json.Marshal(struct {
			Type string `json:"type"`
			Data any    `json:"data"`
		}{kind, data})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	write("session", struct {
		Version int
		Session session.Session
	}{3, session.Session{ID: root, CreatedAt: at}})
	var seq sessionstore.Sequence
	const raw = `{"input_tokens":0,"provider_measurement":9007199254740993}`
	appendRecord := func(r sessionstore.HostRecord) {
		t.Helper()
		seq++
		write("item", struct{ Item sessionstore.Item }{sessionstore.Item{Sequence: seq, RecordedAt: at.Add(time.Duration(seq) * time.Second), Kind: sessionstore.ItemHostRecord, Data: r}})
	}
	appendRecord(sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity,
		Activity: &llm.ActivityRecord{Kind: "claude_usage", Usage: &llm.Usage{Raw: []byte(raw)}}})
	reader := NewTreeReader(dir)
	now := at.Add(time.Hour)
	readScreen := func() TreeData {
		t.Helper()
		data, err := reader.Read(t.Context(), root, now, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if activities := readScreen().Report.Activities; len(activities) != 1 || string(activities[0].Usage.Raw) != "{}" {
		t.Fatal("screen read kept the original usage payload")
	}
	// The same reader must restore both a cached offset and a newly appended
	// one, while leaving neither body in the regular output afterwards.
	appendRecord(sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostContext,
		Context: &sessionstore.ContextRecord{Kind: "provider_conversation",
			Conversation: &llm.ConversationRecord{Compacted: true, Usage: &llm.Usage{Raw: []byte(raw), OutputTokens: 1}}}})
	exported, err := reader.ReadExport(t.Context(), root, now, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The unchanged all-history reader at f13bc0c encoded 40,332 bytes.
	checkAnalysisExportDigest(t, exported.Report, "json", "e8faa8995247922957aa85419964917ef3f6d18feee491ad915576cfd6a636ff")
	if r := readScreen().Report; string(r.Activities[0].Usage.Raw) != "{}" || len(r.Compactions) != 1 || r.Compactions[0].Usage.Raw != nil {
		t.Fatal("export leaked restored payload into the reader projection")
	}
}

func TestTreeNodeRestoresRawUsageOnlyForExport(t *testing.T) {
	at := time.Unix(1800000000, 0).UTC()
	root := NewTreeNode("root", true)
	root.Reset(session.Session{ID: "root", CreatedAt: at})
	child := NewTreeNode("child", false)
	items := make(map[int64]sessionstore.Item)
	activity := func(u *llm.Usage) sessionstore.HostRecord {
		return sessionstore.HostRecord{Kind: sessionstore.HostActivity,
			Activity: &llm.ActivityRecord{Kind: "claude_usage", Usage: u}}
	}
	compaction := func(u *llm.Usage) sessionstore.HostRecord {
		return sessionstore.HostRecord{Kind: sessionstore.HostContext, Context: &sessionstore.ContextRecord{
			Conversation: &llm.ConversationRecord{Compacted: true, Usage: u}}}
	}
	const raw = `{"input_tokens":0,"provider_measurement":9007199254740993}`
	u := &llm.Usage{Raw: []byte(raw)}
	absent := &llm.Usage{Raw: []byte("null")}
	for i, data := range []sessionstore.HostRecord{activity(nil), compaction(nil), activity(u), compaction(u), activity(absent)} {
		item := sessionstore.Item{Sequence: sessionstore.Sequence(i + 1), RecordedAt: at.Add(time.Duration(i) * time.Second),
			Kind: sessionstore.ItemHostRecord, Data: data}
		offset := 100 + int64(i)*200
		items[offset] = item
		root.ApplyAt(item, offset)
		child.ApplyAt(item, offset)
	}
	if len(root.exportUsage) != 3 || len(child.exportUsage) != 0 {
		t.Fatal("raw references were not limited to the selected root's exported records")
	}
	got := root.acc.Snapshot(at, false, false, nil, nil)
	var offsets []int64
	if err := root.RestoreExport(&got, func(offset int64) (sessionstore.Item, error) {
		offsets = append(offsets, offset)
		return items[offset], nil
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(offsets, []int64{500, 700, 900}) {
		t.Fatalf("export read unneeded records or lost canonical order: %v", offsets)
	}
	// Full exports from the pre-removal accumulator, including the raw
	// integer (larger than 2^53) and explicit null in the JSON export.
	checkAnalysisExportDigest(t, got, "json", "89bf4eae0a93335cdb474796a09a709582c60c991b77198f9a4d1560a679ff49")
	checkAnalysisExportDigest(t, got, "markdown", "f0c17a9021de34eed0b6bed86272f5e41e5fb7e09201e8cab7ad09de418e07b1")
	got.Activities[1].Usage.Raw[0] = '['
	if string(u.Raw) != raw || string(root.acc.activities[1].Usage.Raw) != "{}" ||
		root.acc.activities[2].Usage.Raw != nil || string(root.acc.compactions[1].Usage.Raw) != "{}" {
		t.Fatal("restore shared raw data with the read buffer or projection")
	}
	if err := root.RestoreExport(&got, func(int64) (sessionstore.Item, error) {
		return items[700], nil // offset no longer refers to the expected sequence/kind
	}); err == nil {
		t.Fatal("restore accepted an item from the wrong canonical position")
	}
	root.Reset(session.Session{ID: "root", CreatedAt: at})
	if len(root.exportUsage) != 0 {
		t.Fatal("replacement log kept obsolete export locations")
	}
}
