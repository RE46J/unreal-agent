package host

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
)

// Run alone with -run '^$' -bench '^BenchmarkRecordReads(Gzip)?$' -benchtime=1x.
// Linux rchar includes cached file reads, sidecars and read-ahead, not just
// storage-device traffic. Hash results outside each timed interval.
func BenchmarkRecordReads(b *testing.B)     { benchmarkRecordReads(b, false) }
func BenchmarkRecordReadsGzip(b *testing.B) { benchmarkRecordReads(b, true) }
func benchmarkRecordReads(b *testing.B, compressed bool) {
	b.StopTimer()
	dir := filepath.Join(b.TempDir(), "sessions")
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const needle = "needle: 原文\nquoted \"word\""
	const root = session.ID("main")
	const children = 100
	child := identity.ChildID(root, "work-100")
	grand := identity.ChildID(child, "work-300")
	check := func(err error) {
		b.Helper()
		if err != nil {
			b.Fatal(err)
		}
	}
	store, err := localfile.New(dir)
	check(err)
	var total int64
	body := strings.Repeat("x", 32<<10)
	var write func(session.ID, operation.ID, session.ID, int)
	write = func(parent session.ID, handle operation.ID, id session.ID, n int) {
		path := filepath.Join(dir, string(id)+".session.jsonl")
		f, err := os.Create(path)
		check(err)
		out := bufio.NewWriterSize(f, 256<<10)
		line := func(kind string, data any) {
			raw, err := json.Marshal(struct {
				Type string `json:"type"`
				Data any    `json:"data"`
			}{kind, data})
			check(err)
			_, err = out.Write(raw)
			check(err)
			check(out.WriteByte('\n'))
		}
		start := at.Add(time.Duration(n) * time.Hour)
		line("session", struct {
			Version int
			Session session.Session
		}{3, session.Session{ID: id, CreatedAt: start}})
		var seq sessionstore.Sequence
		item := func(kind sessionstore.ItemKind, data any) {
			seq++
			line("item", struct{ Item sessionstore.Item }{sessionstore.Item{Sequence: seq, RecordedAt: start.Add(time.Duration(seq) * time.Millisecond), Kind: kind, Data: data}})
		}
		config := []byte(`{}`)
		if n != 0 {
			config, err = json.Marshal(map[string]any{"ChildID": id, "OperationID": handle})
			check(err)
		}
		item(sessionstore.ItemHostRecord, sessionstore.HostRecord{Version: 1, Kind: "configuration", Configuration: config})
		item(sessionstore.ItemInput, input("probe", fmt.Sprintf("%s #%d", needle, n)))
		var descendants []int
		if n == 0 {
			for i := 1; i <= children; i++ {
				descendants = append(descendants, i)
			}
		} else if n <= children {
			descendants = []int{children + 2*n - 1, children + 2*n}
		}
		for _, k := range descendants {
			opID := operation.ID(fmt.Sprintf("work-%03d", k))
			cid := identity.ChildID(id, opID)
			write(id, opID, cid, k)
			in, op := recordStart(b, id, opID, cid)
			item(sessionstore.ItemInput, in)
			line("operation", struct {
				Operation  operation.Operation
				RecordedAt time.Time
			}{op, start.Add(time.Duration(seq) * time.Millisecond)})
		}
		turns := 256
		if n == 0 {
			turns = 10240
		}
		var prev session.TurnID
		for i := range turns {
			tid := session.TurnID(fmt.Sprintf("turn-%d", i))
			item(sessionstore.ItemTurn, session.Turn{ID: tid, PreviousTurnID: prev, Type: session.TurnRegular})
			item(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: tid, Response: llm.Response{Model: "synthetic", Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: body}}}}})
			prev = tid
		}
		check(out.Flush())
		check(f.Close())
		info, err := os.Stat(path)
		check(err)
		total += info.Size()
		if n != 0 {
			ok, err := store.ArchiveChild(b.Context(), localfile.ArchiveEntry{ParentID: parent, ChildID: id, OperationID: handle, Status: operation.StatusCompleted})
			check(err)
			if !ok {
				b.Fatal("archive failed")
			}
		} else {
			b.Logf("parent=%d total=%d bytes", info.Size(), total)
		}
	}
	write("", "", root, 0)
	if compressed {
		var before, after int64
		var count int
		check(store.ConvertArchives(b.Context(), true, 0, func(r localfile.ArchiveConversion) {
			if !r.Changed || r.Err != nil {
				b.Fatal(r)
			}
			count++
			before += r.Before
			after += r.After
		}))
		if count != 3*children {
			b.Fatal("unexpected archive count", count)
		}
		b.Logf("archive=%d compressed=%d total=%d bytes", before, after, total-before+after)
	}
	open := func() (*Host, *Session) {
		ready := make(chan struct{})
		h, err := New(b.Context(), Config{Directory: dir, Build: func(ctx context.Context, id session.ID) (Runtime, error) {
			r, err := factory(modelFunc(echo))(ctx, id)
			r.AfterRestore = func() { close(ready) }
			return r, err
		}})
		check(err)
		s, err := h.Resume(b.Context(), Options{ID: root, Policy: permission.Unrestricted()})
		check(err)
		select {
		case <-ready:
		case <-s.Done():
			b.Fatal("restore failed", s.Wait(b.Context()))
		}
		return h, s
	}
	rchar := func() int64 {
		data, err := os.ReadFile("/proc/self/io")
		check(err)
		var n int64
		_, err = fmt.Sscanf(string(data), "rchar: %d", &n)
		check(err)
		return n
	}
	h, s := open()
	defer func() { check(h.Close()) }()
	find := func(q record.Query, want int) func() any {
		return func() any {
			got, err := s.RecordFind(b.Context(), q)
			check(err)
			if len(got) != want {
				b.Fatalf("%+v: got %d matches, want %d", q, len(got), want)
			}
			return got
		}
	}
	show := func(id session.ID) func() any {
		return func() any {
			page, err := s.RecordShow(b.Context(), record.Input(string(id), 2, record.UserMessage), 0)
			check(err)
			if !strings.Contains(string(page.Bytes), needle) {
				b.Fatal("missing evidence")
			}
			return page
		}
	}
	measure := func(name string, run func() any) {
		before := rchar()
		b.StartTimer()
		start := time.Now()
		got := run()
		elapsed := time.Since(start)
		b.StopTimer()
		read := rchar() - before
		raw, err := json.Marshal(got)
		check(err)
		b.Logf("%s %.3f ms %d B %x", name, elapsed.Seconds()*1000, read, sha256.Sum256(raw))
	}
	timed := record.Query{Kind: record.UserMessage, Text: needle, From: at.Add(299 * time.Hour), Before: at.Add(301 * time.Hour)}
	measure("first", find(timed, 2))
	for range b.N {
		measure("text", find(record.Query{Text: needle}, 301))
		measure("kind", find(record.Query{Kind: record.UserMessage, Text: needle}, 301))
		measure("time", find(timed, 2))
		measure("handle", find(record.Query{Kind: record.UserMessage, Handle: "work-300", Text: needle}, 1))
		measure("self", show(root))
		measure("child", show(child))
		measure("grandchild", show(grand))
		check(h.Close())
		h, s = open()
		measure("restart", find(timed, 2))
	}
	var indexBytes int64
	check(filepath.WalkDir(filepath.Dir(dir), func(path string, e os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(path, ".record-index") {
			info, err := e.Info()
			if err != nil {
				return err
			}
			indexBytes += info.Size()
		}
		return err
	}))
	b.Logf("indexes=%d bytes", indexBytes)
}

func recordStart(t testing.TB, parent session.ID, handle operation.ID, child session.ID) (inbox.Input, operation.Operation) {
	t.Helper()
	plan, err := json.Marshal(archivePlan{Version: 1, Action: "start", ParentID: parent, ChildID: child})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := operation.NewRemoteJobSpec(operation.RemoteJobPlan{Type: "subagent", Version: 1, Data: plan})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(inbox.ControlMessage{Mode: inbox.DispatchOperation, Parameters: inbox.OperationIntent{OperationID: string(handle), ToolName: "SubagentStart", Spec: raw}})
	if err != nil {
		t.Fatal(err)
	}
	in := inbox.Input{ID: inbox.ID(handle), Kind: inbox.InputControl, Payload: payload}
	op, err := sessionstore.DecodeOperationIntent(in)
	if err != nil {
		t.Fatal(err)
	}
	op.Status = operation.StatusCompleted
	return in, op
}
