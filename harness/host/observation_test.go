package host

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func TestObservePagesKeepsFixedCursorAndPageOperations(t *testing.T) {
	ctx := t.Context()
	store, err := localfile.New(t.TempDir())
	mustHistory(t, err)
	const id session.ID = "observation-prefix"
	lease, err := store.AcquireWriter(id)
	mustHistory(t, err)
	defer lease.Close()
	snapshot, err := store.Create(ctx, id)
	mustHistory(t, err)
	op := operation.Operation{ID: "work", Type: "fixture", Version: 1, Status: operation.StatusReady, State: []byte(`{"step":1}`)}
	pending := operation.Operation{ID: "pending", ToolName: "Fixture", Type: "fixture", Version: 1, Status: operation.StatusAwaiting, State: []byte(`{"step":2}`)}
	mustHistory(t, store.AppendTurn(ctx, id, session.Turn{ID: "turn", Type: session.TurnRegular}))
	for i := 2; i <= 2050; i++ {
		if i == 2 {
			mustHistory(t, appendHistoryIntent(ctx, store, id, "pending-intent", pending))
			continue
		}
		if i == 1025 {
			mustHistory(t, store.AppendToolCallStatus(ctx, id, sessionstore.ToolCallStatus{TurnID: "turn", CallID: "call", Status: tool.CallStatus{WaitingFor: []operation.ID{op.ID}}, Operations: []operation.Operation{op}}))
			continue
		}
		mustHistory(t, store.AppendInput(ctx, id, input(fmt.Sprint(i), strings.Repeat("long text ", 100))))
	}
	op.Status, op.State = operation.StatusCompleted, []byte(`{"step":2}`)
	mustHistory(t, store.SaveOperation(ctx, id, op))
	mustHistory(t, store.SaveOperation(ctx, id, pending))
	items, err := store.OpenRestoreView(ctx, id)
	mustHistory(t, err)
	transcript, ops, err := items.Take(ctx, id)
	mustHistory(t, err)
	s := &Session{ID: id, store: store, snapshot: snapshot, Generation: "generation", revision: 7}
	s.restoreItems(transcript)
	for _, op := range ops {
		s.setOperation(op)
	}
	store.AddObserver(func(_ session.ID, item sessionstore.Item) { s.rememberItem(item, true) })
	w := &serializedStore{s}
	pages, cursor := 0, sessionstore.BeforeFirst
	err = s.ObservePages(ctx, 2, func(v View) error {
		pages++
		want := []operation.Operation{pending}
		if pages == 2 {
			want = append(want, op)
		}
		if !reflect.DeepEqual(v.Operations, want) || v.Generation != s.Generation || v.Revision != 7 ||
			v.History.More != (pages < 3) || len(v.History.Items) > 1024 {
			t.Fatal("observation changed the original prefix or page Operations", pages, v.Operations)
		}
		v.Operations[0].State[0] = '['
		if pages == 1 {
			if !s.mu.TryLock() {
				t.Fatal("stream retained the Session lock while sending")
			}
			s.mu.Unlock()
			mustHistory(t, w.AppendInput(ctx, id, input("during", "during observation")))
			late := op
			late.State = []byte(`{"step":3}`)
			mustHistory(t, w.SaveOperation(ctx, id, late))
		}
		for _, item := range v.History.Items {
			cursor++
			if item.Sequence != cursor {
				t.Fatal("observation lost a sequence", cursor, item.Sequence)
			}
			if cursor == 1 || cursor == 2 || cursor == 1025 {
				continue
			}
			body := item.Data.(inbox.Input).Payload
			long := len(body) > 500
			if long != (cursor > 2048) {
				t.Fatal("observation did not preserve only the requested recent bodies", cursor)
			}
		}
		if cursor != v.History.NextAfter {
			t.Fatal("page cursor does not match its items")
		}
		return nil
	})
	if err != nil || pages != 3 || cursor != 2050 {
		t.Fatal("observation did not page the full prefix", err, pages, cursor)
	}
	sub, err := s.Subscribe(cursor, 128, 32)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	v := sub.Initial
	if v.Revision != 9 || len(v.History.Items) != 1 || v.History.Items[0].Sequence != 2051 ||
		len(v.Operations) != 1 || !reflect.DeepEqual(v.Operations[0], pending) {
		t.Fatal("subscribe lost operations or concurrent append", v)
	}
	if got, ok := s.Operation(op.ID); !ok || string(got.State) != `{"step":3}` {
		t.Fatal("new observation did not advance the Operation checkpoint", got, ok)
	}
}

func TestObservationRetainsMetadataRecentHistoryAndCanonicalBodies(t *testing.T) {
	s := &Session{ID: "s", snapshot: sessionstore.Snapshot{Session: session.Session{ID: "s"}}}
	body := strings.Repeat("a", 159) + "👨‍👩‍👧‍👦" + strings.Repeat("private old body ", 2000)
	usage := llm.Usage{InputTokens: 12, OutputTokens: 3, Unknown: []llm.UsageField{llm.UsageCachedInput}, Raw: []byte(`{"attribution":{"items":{"old-raw-usage":12}}}`)}
	timing := &llm.GenerationStatistics{Model: "model", Source: "provider_api", DurationMicros: 500000, Tokens: llm.TokenCounts{Output: 3, OutputKnown: true}}
	items := []sessionstore.Item{
		{Kind: sessionstore.ItemInput, Data: input("old", body)},
		{Kind: sessionstore.ItemModelResponse, Data: sessionstore.ModelResponse{TurnID: "turn", Response: llm.Response{ID: "response", Model: "model", Usage: usage, Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: body}}, {Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "call", Name: "Read", Arguments: `{"path":"file.go"}`}}}}}},
		{Kind: sessionstore.ItemHostRecord, Data: sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostContext, Context: &sessionstore.ContextRecord{Text: body, Usage: &llm.Usage{InputTokens: 5}, Conversation: &llm.ConversationRecord{Usage: &llm.Usage{OutputTokens: 2}}}}},
		{Kind: sessionstore.ItemToolCallStatus, Data: sessionstore.ToolCallStatus{CallID: "call", Operations: []operation.Operation{{ID: "read", Type: "read", ToolName: "Read", Status: operation.StatusCompleted, State: []byte(`{"old":"opaque"}`)}}}},
	}
	for range 140 {
		items = append(items, sessionstore.Item{Kind: sessionstore.ItemInput, Data: inbox.Input{ID: "tail", Kind: inbox.InputExternal, Payload: []byte(`"recent full body"`)}})
	}
	for i := range items {
		items[i].Sequence = sessionstore.Sequence(i + 1)
	}
	data := items[1].Data.(sessionstore.ModelResponse)
	data.Response.Generation = timing
	items[1].Data = data
	s.items, s.lastItem = items, sessionstore.Sequence(len(items))
	before, err := json.Marshal(s.items)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.Observe(t.Context(), 128)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte("private old body")) || bytes.Contains(encoded, []byte("opaque")) || bytes.Contains(encoded, []byte("old-raw-usage")) {
		t.Fatal("observation retained old bodies")
	}
	var public View
	if err := json.Unmarshal(encoded, &public); err != nil {
		t.Fatal("observation must survive the actual gateway codec", err)
	}
	if public.History.NextAfter != sessionstore.Sequence(len(items)) || public.History.More || len(public.History.Items) != len(items) {
		t.Fatal("observation changed canonical cursor")
	}
	for i := len(items) - 128; i < len(items); i++ {
		if !reflect.DeepEqual(public.History.Items[i], ProjectHistoryItem(items[i])) {
			t.Fatal("recent transcript changed", i)
		}
	}
	response := public.History.Items[1].Data.(sessionstore.ModelResponse)
	if response.Response.ID != "response" || response.Response.Model != "model" || response.Response.Usage.InputTokens != 12 || response.Response.Output[1].Data.(llm.ToolCall).Arguments != `{"path":"file.go"}` {
		t.Fatal("activity, usage or target linkage lost")
	}
	if response.Response.Output[0].Data.(llm.Message).Text != strings.Repeat("a", 159)+"👨‍👩‍👧‍👦" {
		t.Fatal("grapheme crossing the display boundary was cut")
	}
	if string(response.Response.Usage.Raw) != "{}" || !reflect.DeepEqual(response.Response.Usage.Unknown, usage.Unknown) {
		t.Fatal("observation lost reported-usage metadata")
	}
	if response.Response.Generation == nil || *response.Response.Generation != *timing {
		t.Fatal("observation lost output speed metadata")
	}
	projection := v.History.Items[1].Data.(sessionstore.ModelResponse)
	projection.Response.Usage.Unknown[0] = llm.UsageOutput
	after, _ := json.Marshal(s.items)
	if !bytes.Equal(before, after) {
		t.Fatal("observation changed canonical in-memory values")
	}
	full, err := s.Inspect(0, len(items))
	if err != nil {
		t.Fatal(err)
	}
	if got := full.History.Items[1].Data.(sessionstore.ModelResponse).Response.Output[0].Data.(llm.Message).Text; got != body {
		t.Fatal("explicit history lost original text")
	}
	if got := full.History.Items[1].Data.(sessionstore.ModelResponse).Response.Usage; !reflect.DeepEqual(got, usage) {
		t.Fatal("explicit history lost original usage")
	}
}
