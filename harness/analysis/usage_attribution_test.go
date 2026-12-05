package analysis

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/openaicodex"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// Codex usage objects with the attribution of the counters to each input item
// and request field: a first request, and a second that reads the cache.
var codexAttributedUsage = []string{
	`{"input_tokens":6114,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0,"cache_write_tokens_details":{"ttl_30m_tokens":0,"ttl_12h_tokens":0}},` +
		`"output_tokens":92,"output_tokens_details":{"reasoning_tokens":31},"total_tokens":6206,"attribution":{"items":{` +
		`"msg_a":{"input_tokens":5112,"cached_tokens":0,"cache_write_tokens":0,"output_tokens":0,"content":[{"input_tokens":5000,"cached_tokens":0,"cache_write_tokens":0,"output_tokens":0},{"input_tokens":112,"cached_tokens":0,"cache_write_tokens":0,"output_tokens":0}]},` +
		`"fc_b":{"input_tokens":12,"cached_tokens":0,"cache_write_tokens":0,"output_tokens":92}},` +
		`"request_fields":{"tools":{"input_tokens":990,"cached_tokens":0,"cache_write_tokens":0,"output_tokens":0}}}}`,
	`{"input_tokens":6291,"input_tokens_details":{"cached_tokens":6114,"cache_write_tokens":0,"cache_write_tokens_details":{"ttl_30m_tokens":0,"ttl_12h_tokens":0}},` +
		`"output_tokens":140,"output_tokens_details":{"reasoning_tokens":64},"total_tokens":6431,"attribution":{"items":{` +
		`"msg_a":{"input_tokens":5112,"cached_tokens":5112,"cache_write_tokens":0,"output_tokens":0,"content":[{"input_tokens":5000,"cached_tokens":5000,"cache_write_tokens":0,"output_tokens":0},{"input_tokens":112,"cached_tokens":112,"cache_write_tokens":0,"output_tokens":0}]},` +
		`"fc_b":{"input_tokens":12,"cached_tokens":12,"cache_write_tokens":0,"output_tokens":0},` +
		`"fco_c":{"input_tokens":175,"cached_tokens":0,"cache_write_tokens":0,"output_tokens":0,"content":[{"input_tokens":175,"cached_tokens":0,"cache_write_tokens":0,"output_tokens":0}]},` +
		`"fc_e":{"input_tokens":2,"cached_tokens":0,"cache_write_tokens":0,"output_tokens":140}},` +
		`"request_fields":{"tools":{"input_tokens":990,"cached_tokens":990,"cache_write_tokens":0,"output_tokens":0}}}}`,
}

// Responses from the Codex client record the totals of the attribution, not
// its entries. Records written before, with the entries, are still read, and
// both give the same usage and cache numbers in /analyze, its export, the
// usage panel and the cache totals of viewer.AddUsage.
func TestCodexAttributionTotalsKeepUsageAndCacheNumbers(t *testing.T) {
	var served atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		i := int(served.Add(1)) - 1
		if i >= len(codexAttributedUsage) {
			http.Error(w, "unexpected request", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, `data: {"type":"response.completed","response":{"id":"resp_%d","status":"completed","output":[`+
			`{"id":"msg_out%d","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"answer %d","annotations":[]}]}],`+
			`"usage":%s}}`+"\n\n", i, i, i, codexAttributedUsage[i])
	}))
	defer server.Close()
	client, err := openaicodex.NewClient(openaicodex.Config{AccessToken: "subscription-token", AccountID: "account", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	current := make([]llm.Response, len(codexAttributedUsage))
	previous := make([]llm.Response, len(codexAttributedUsage))
	for i, usage := range codexAttributedUsage {
		r, err := client.Respond(t.Context(), llm.Request{Model: llm.Model{ID: "gpt-fixture"}, PublicHistory: true}, llm.RequestOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(r.Usage.Raw, []byte(`"attribution":`)) || !bytes.Contains(r.Usage.Raw, []byte(`"attribution_totals":`)) {
			t.Fatalf("response %d usage kept the attribution entries: %s", i, r.Usage.Raw)
		}
		current[i] = r
		// Before the totals, the record kept the provider's usage verbatim.
		previous[i] = r
		previous[i].Usage.Raw = jsontext.Value(usage)
	}

	// The session store writes the responses as the client returned them: the
	// record keeps the totals and not the entries.
	recordDir := t.TempDir()
	store, err := localfile.New(recordDir)
	if err != nil {
		t.Fatal(err)
	}
	const recorded session.ID = "recorded"
	if _, err := store.Create(t.Context(), recorded); err != nil {
		t.Fatal(err)
	}
	var last session.TurnID
	for i, r := range current {
		turn := session.TurnID(fmt.Sprintf("turn-%d", i))
		if err := store.AppendTurn(t.Context(), recorded, session.Turn{ID: turn, PreviousTurnID: last, Type: session.TurnRegular}); err != nil {
			t.Fatal(err)
		}
		if err := store.AppendModelResponse(t.Context(), recorded, sessionstore.ModelResponse{TurnID: turn, Response: r}); err != nil {
			t.Fatal(err)
		}
		last = turn
	}
	record, err := os.ReadFile(filepath.Join(recordDir, string(recorded)+".session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(record, []byte(`"attribution_totals":`)) != len(current) || bytes.Contains(record, []byte(`"attribution":`)) {
		t.Fatalf("the record kept the attribution entries or lost the totals: %.2000s", record)
	}

	const root session.ID = "root"
	at := time.Unix(1800000000, 0).UTC()
	now := at.Add(time.Hour)
	items := func(responses []llm.Response) []sessionstore.Item {
		// The configuration makes the turns' runtime known, so a partial
		// usage can only come from the responses.
		out := []sessionstore.Item{{Sequence: 1, RecordedAt: at, Kind: sessionstore.ItemHostRecord, Data: sessionstore.HostRecord{Version: 1, Kind: "configuration",
			Configuration: []byte(`{"Provider":{"provider":"openai-codex","model":{"id":"gpt-fixture"}},"ReasoningEffort":"high"}`)}}}
		var before session.TurnID
		for i, r := range responses {
			turn := session.TurnID(fmt.Sprintf("turn-%d", i))
			out = append(out,
				sessionstore.Item{Sequence: sessionstore.Sequence(len(out) + 1), RecordedAt: at.Add(time.Duration(20*i) * time.Second), Kind: sessionstore.ItemTurn,
					Data: session.Turn{ID: turn, PreviousTurnID: before, Type: session.TurnRegular}},
				sessionstore.Item{Sequence: sessionstore.Sequence(len(out) + 2), RecordedAt: at.Add(time.Duration(20*i+7) * time.Second), Kind: sessionstore.ItemModelResponse,
					Data: sessionstore.ModelResponse{TurnID: turn, Response: r}})
			before = turn
		}
		return out
	}
	writeLog := func(responses []llm.Response) (string, []byte) {
		t.Helper()
		dir := t.TempDir()
		var log bytes.Buffer
		line := func(kind string, data any) {
			encoded, err := json.Marshal(struct {
				Type string `json:"type"`
				Data any    `json:"data"`
			}{kind, data})
			if err != nil {
				t.Fatal(err)
			}
			log.Write(append(encoded, '\n'))
		}
		line("session", struct {
			Version int
			Session session.Session
		}{3, session.Session{ID: root, CreatedAt: at}})
		for _, item := range items(responses) {
			line("item", struct{ Item sessionstore.Item }{item})
		}
		if err := os.WriteFile(filepath.Join(dir, string(root)+".session.jsonl"), log.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir, log.Bytes()
	}
	type numbers struct {
		Screen, Export, Panel, Accumulated []byte
		Cache                              viewer.Usage
		Reported                           []llm.TokenCounts
		Entries                            bool // the log has attribution entries
	}
	read := func(responses []llm.Response) numbers {
		t.Helper()
		dir, log := writeLog(responses)
		var n numbers
		reader := NewTreeReader(dir)
		data, err := reader.Read(t.Context(), root, now, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if u := data.Report.Usage; !u.Known || u.Partial || u.Responses != 2 || u.Input != 12405 || u.CachedInput != 6114 || u.Output != 232 || u.Reasoning != 95 {
			t.Fatalf("analysis usage = %+v", u)
		}
		exported, err := reader.ReadExport(t.Context(), root, now, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		panel, err := subagent.OpenUsageReader(dir)
		if err != nil {
			t.Fatal(err)
		}
		report, err := panel.Read(t.Context(), root, now, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if report.All.Totals.Calls != 2 {
			t.Fatalf("usage panel calls = %d, want 2", report.All.Totals.Calls)
		}
		accumulator := New(root)
		for _, item := range items(responses) {
			accumulator.Apply(host.HistoryItem{Sequence: item.Sequence, RecordedAt: item.RecordedAt, Data: item.Data})
			if response, ok := item.Data.(sessionstore.ModelResponse); ok {
				viewer.AddUsage(&n.Cache, response.Response.Usage)
				n.Reported = append(n.Reported, llm.ReportedTokens(response.Response.Usage))
			}
		}
		for _, v := range []struct {
			dst   *[]byte
			value any
		}{{&n.Screen, data}, {&n.Export, exported}, {&n.Panel, report}, {&n.Accumulated, accumulator.Snapshot(now, false, false, nil, nil)}} {
			encoded, err := json.Marshal(v.value)
			if err != nil {
				t.Fatal(err)
			}
			// Maps are encoded in no particular order; compare sorted members.
			canonical := jsontext.Value(encoded)
			if err := canonical.Canonicalize(); err != nil {
				t.Fatal(err)
			}
			*v.dst = canonical
		}
		n.Entries = bytes.Contains(log, []byte(`"attribution":`))
		return n
	}
	before, after := read(previous), read(current)
	if !before.Entries || after.Entries {
		t.Fatalf("attribution entries in the earlier log %t and in the new one %t, want true and false", before.Entries, after.Entries)
	}
	for _, c := range []struct {
		name          string
		before, after []byte
	}{{"analysis", before.Screen, after.Screen}, {"analysis export", before.Export, after.Export},
		{"usage panel", before.Panel, after.Panel}, {"accumulated analysis", before.Accumulated, after.Accumulated}} {
		if !bytes.Equal(c.before, c.after) {
			t.Errorf("%s differs:\nbefore %s\nafter  %s", c.name, c.before, c.after)
		}
	}
	if !reflect.DeepEqual(before.Cache, after.Cache) || !reflect.DeepEqual(before.Reported, after.Reported) || after.Cache.Input != 12405 || after.Cache.CachedInput != 6114 {
		t.Errorf("cache totals %+v %v, want %+v %v", after.Cache, after.Reported, before.Cache, before.Reported)
	}
}
