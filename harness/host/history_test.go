package host

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// These display-only fixtures include incomplete and malformed records which
// a real writer would reject. Keep their source in-memory for this test only.
func appendHistoryFixture(s *Session, item sessionstore.Item) {
	s.lastItem++
	item.Sequence = s.lastItem
	s.items = append(s.items, item)
	s.indexHistoryItem(item)
}

func TestHistoryCopyContextAcrossPageBoundary(t *testing.T) {
	s := &Session{}
	add := func(kind sessionstore.ItemKind, data any) {
		appendHistoryFixture(s, sessionstore.Item{Kind: kind, Data: data})
	}
	peer := func(kind string) inbox.Input {
		return inbox.Input{Kind: inbox.InputPeer, Payload: []byte(fmt.Sprintf(`{"Version":1,"Sender":"child","Target":"s","Handle":"h","Kind":%q,"Text":"note"}`, kind))}
	}
	add(sessionstore.ItemInput, inbox.Input{Kind: inbox.InputExternal, Payload: []byte(`"question"`)})
	add(sessionstore.ItemTurn, session.Turn{ID: "compact", Type: session.TurnCompaction})
	add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: "compact"})
	add(sessionstore.ItemTurn, session.Turn{ID: "regular", Type: session.TurnRegular})
	add(sessionstore.ItemInput, peer("ready"))
	add(sessionstore.ItemInput, peer("progress"))
	add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: "regular"})
	add(sessionstore.ItemInput, peer("ended"))
	add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: "regular"})
	add(sessionstore.ItemInput, inbox.Input{Kind: inbox.InputExternal, Payload: []byte(`"next question"`)})
	add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: "regular"})
	add(sessionstore.ItemInput, inbox.Input{Kind: inbox.InputPeer, Payload: []byte(`{`)})
	add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: "regular"})
	// Copy keeps the main agent's text after children's messages too, so only
	// the compaction turn needs context.
	for _, test := range []struct {
		sequence sessionstore.Sequence
		internal []session.TurnID
	}{{3, []session.TurnID{"compact"}}, {7, nil}, {9, nil}, {11, nil}, {13, nil}} {
		v, err := s.InspectBefore(test.sequence+1, 1)
		if err != nil {
			t.Fatal(err)
		}
		c := v.History.CopyContext
		if c == nil || c.Background || !reflect.DeepEqual(c.InternalTurns, test.internal) {
			t.Fatalf("copy context at %d: %+v", test.sequence, c)
		}
	}
	page, err := s.InspectBefore(4, 1)
	if err != nil {
		t.Fatal(err)
	}
	page.History.CopyContext.InternalTurns[0] = "mutated"
	again, err := s.InspectBefore(4, 1)
	if err != nil || again.History.CopyContext.InternalTurns[0] != "compact" {
		t.Fatal("copy context aliases Host", err)
	}
}

func TestInspectBeforeTailAndPredecessors(t *testing.T) {
	s := &Session{Generation: "g"}
	for i := range 3000 {
		appendHistoryFixture(s, sessionstore.Item{Kind: sessionstore.ItemTurn, Data: session.Turn{ID: session.TurnID(fmt.Sprintf("turn-%d", i)), Type: session.TurnRegular}})
	}
	page, err := s.InspectBefore(0, 128)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.History.Items) != 128 || page.History.Items[0].Sequence != 2873 || page.History.NextAfter != 3000 || page.History.More || !page.History.Older {
		t.Fatal("wrong tail", page.History)
	}
	first := page.History.Items[0].Sequence
	total := 128
	for page.History.Older {
		page, err = s.InspectBefore(first, 128)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.History.Items) == 0 {
			t.Fatal("no progress")
		}
		if page.History.Items[len(page.History.Items)-1].Sequence != first-1 {
			t.Fatal("page overlap/gap")
		}
		for i, item := range page.History.Items {
			if item.Sequence != page.History.Items[0].Sequence+sessionstore.Sequence(i) {
				t.Fatal("page order")
			}
		}
		first = page.History.Items[0].Sequence
		total += len(page.History.Items)
	}
	if first != 1 || total != 3000 {
		t.Fatal(first, total)
	}
	empty, err := s.InspectBefore(1, 128)
	if err != nil || len(empty.History.Items) != 0 || empty.History.Older {
		t.Fatal("exclusive beginning", err)
	}
	// Pages and summary carry no mutable aliases into the Host.
	page.HistoryState.TurnID = "changed"
	latest, _ := s.InspectBefore(0, 1)
	if latest.HistoryState.TurnID != "turn-2999" {
		t.Fatal("summary aliases Host")
	}
}

func TestHistoryTailStateSurvivesOmittedPrefix(t *testing.T) {
	s := &Session{}
	add := func(kind sessionstore.ItemKind, data any) {
		if input, ok := data.(inbox.Input); ok && input.ID == "" {
			input.ID = inbox.ID(fmt.Sprintf("input-%d", len(s.items)+1))
			data = input
		}
		appendHistoryFixture(s, sessionstore.Item{Kind: kind, Data: data})
	}
	add(sessionstore.ItemHostRecord, sessionstore.HostRecord{Version: 1, Kind: "configuration", Configuration: []byte(`{"Workspace":"/synthetic","Provider":{"provider":"claude-code","model":{"id":"m"}}}`)})
	add(sessionstore.ItemInput, inbox.Input{Kind: inbox.InputPeer, Payload: []byte(`{"Version":1,"Sender":"child","Target":"s","Handle":"worker","Kind":"ended","Text":"background"}`)})
	for range 300 {
		add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: "t", Response: llm.Response{Model: "m", Usage: llm.Usage{InputTokens: 3, OutputTokens: 2}, Generation: &llm.GenerationStatistics{Model: "m"}}})
	}
	v, err := s.InspectBefore(0, 128)
	if err != nil {
		t.Fatal(err)
	}
	h := v.HistoryState
	if !v.History.Background || !h.Background || h.Selection == nil || h.Selection.Model != "m" || h.CacheTotal.InputTokens != 900 || h.CacheTotal.OutputTokens != 600 || h.UsageResponses != 300 || h.UsagePartial {
		t.Fatalf("incorrect tail state: %+v", h)
	}
	v.HistoryState.Configuration[0] = ' '
	again, err := s.InspectBefore(0, 128)
	if err != nil || again.HistoryState.Configuration[0] != '{' {
		t.Fatal("configuration alias", err)
	}
	forward, err := s.Inspect(0, 1)
	if err != nil || forward.History.Items[0].Sequence != 1 || forward.History.NextAfter != 1 || !forward.History.More {
		t.Fatal("changed forward semantics")
	}
}

func TestHistoryReceiptsAcrossPageBoundary(t *testing.T) {
	s := &Session{}
	at := time.Unix(100, 0)
	items := []sessionstore.Item{
		{Sequence: 1, Kind: sessionstore.ItemModelResponse, Data: sessionstore.ModelResponse{Response: llm.Response{Output: []llm.Item{{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "call", Name: "Read", Arguments: `{"path":"file.go"}`}}}}}},
		{Sequence: 2, Kind: sessionstore.ItemToolCallStatus, RecordedAt: at, Data: sessionstore.ToolCallStatus{CallID: "call", Operations: []operation.Operation{{ID: "op", ToolName: "Read", Status: operation.StatusReady}}}},
		{Sequence: 3, Kind: sessionstore.ItemToolCallStatus, RecordedAt: at.Add(time.Second), Data: sessionstore.ToolCallStatus{CallID: "call", Operations: []operation.Operation{{ID: "op", ToolName: "Read", Status: operation.StatusCompleted}}}},
	}
	for _, item := range items {
		appendHistoryFixture(s, item)
	}
	v, err := s.InspectBefore(2, 128)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.History.Items) != 1 || len(v.HistoryReceipts) != 1 {
		t.Fatal("missing page call status", v.HistoryReceipts)
	}
	r := v.HistoryReceipts[0]
	if r.Status.CallID != "call" || r.Status.Operations[0].Status != operation.StatusCompleted || !r.StartedAt.Equal(at) || !r.At.Equal(at.Add(time.Second)) {
		t.Fatal("wrong latest receipt", r)
	}
	v.HistoryReceipts[0].Status.Operations[0].ID = "mutated"
	again, err := s.InspectBefore(2, 128)
	if err != nil || again.HistoryReceipts[0].Status.Operations[0].ID != "op" {
		t.Fatal("receipt aliases Host", err)
	}
}

func TestHistoryProgressCountsAsReport(t *testing.T) {
	for _, kind := range []string{"message", "progress"} {
		t.Run(kind, func(t *testing.T) {
			s := &Session{}
			appendHistoryFixture(s, sessionstore.Item{Kind: sessionstore.ItemInput, Data: inbox.Input{
				ID: "report", Kind: inbox.InputPeer,
				Payload: []byte(fmt.Sprintf(`{"Version":1,"Sender":"child","Target":"s","Handle":"child-op","Kind":%q,"Text":"working"}`, kind)),
			}})
			// WorkPrefix describes the folded run crossing a page boundary.
			appendHistoryFixture(s, sessionstore.Item{Kind: sessionstore.ItemTurn, Data: session.Turn{ID: "t", Type: session.TurnRegular}})
			view, err := s.InspectBefore(0, 1)
			if err != nil {
				t.Fatal(err)
			}
			work := view.History.WorkPrefix
			if !view.History.Background || work == nil || work.Entries != 1 || len(work.Reports) != 1 || work.Reports[0] != "child" {
				t.Fatalf("progress missing from background reports: %+v", view.History)
			}
		})
	}
}

// The folded run that a page starts in follows the chat: children's messages
// and the main agent's own tool runs join it; the main agent's text and a
// child dispatch end it, also in a turn that a child's message started. A
// page carries the whole run, through its last entry.
func TestHistoryPrefixEndsAtMainAgentText(t *testing.T) {
	s := &Session{}
	add := func(kind sessionstore.ItemKind, data any) {
		appendHistoryFixture(s, sessionstore.Item{Kind: kind, Data: data})
	}
	call := func(name string) llm.Item {
		return llm.Item{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: name, Name: name, Arguments: `{}`}}
	}
	text := func(body string) llm.Item { return llm.Item{Type: llm.ItemMessage, Data: llm.Message{Text: body}} }
	respond := func(output ...llm.Item) {
		add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: "t", Response: llm.Response{Output: output}})
	}
	add(sessionstore.ItemInput, inbox.Input{ID: "report", Kind: inbox.InputPeer, Payload: []byte(`{"Version":1,"Sender":"child","Target":"s","Handle":"h","Kind":"ended","Text":"done"}`)})
	respond(call("Bash"))
	respond(text("plain reply"), call("Read"))
	respond(call("Bash"))
	respond(call("SubagentStart"))
	respond(text("【報告】done"))
	// The report, the Bash run and the Read run of the reply form one run.
	first := &HistoryWork{Entries: 3, Tools: 2, Turns: []session.TurnID{"t"}, Reports: []session.ID{"child"}, Through: 3}
	for _, test := range []struct {
		first sessionstore.Sequence
		want  *HistoryWork
	}{
		{2, first}, {3, first}, {4, nil},
		{5, &HistoryWork{Entries: 1, Tools: 1, Turns: []session.TurnID{"t"}, Through: 4}},
		{6, nil},
	} {
		v, err := s.InspectBefore(test.first+1, 1)
		if err != nil {
			t.Fatal(err)
		}
		got, want := v.History.WorkPrefix, test.want
		if (got == nil) != (want == nil) || got != nil && (got.Entries != want.Entries || got.Tools != want.Tools || got.Through != want.Through || !slices.Equal(got.Turns, want.Turns) || !slices.Equal(got.Reports, want.Reports)) {
			t.Fatalf("page from %d: prefix %+v, want %+v", test.first, got, want)
		}
	}
}

func TestHistoryPrefixWorkAndAttentionBeyondTail(t *testing.T) {
	s := &Session{}
	add := func(kind sessionstore.ItemKind, data any) {
		if input, ok := data.(inbox.Input); ok && input.ID == "" {
			input.ID = inbox.ID(fmt.Sprintf("input-%d", len(s.items)+1))
			data = input
		}
		appendHistoryFixture(s, sessionstore.Item{Kind: kind, Data: data})
	}
	add(sessionstore.ItemInput, inbox.Input{Kind: inbox.InputExternal, Payload: []byte(`"question"`)})
	add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{Response: llm.Response{Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Text: "\x1b[31m【要確認】\x1b[0mApprove this\nsecond line"}}}}})
	add(sessionstore.ItemInput, inbox.Input{Kind: inbox.InputPeer, Payload: []byte(`{"Version":1,"Sender":"child","Target":"s","Handle":"worker","Kind":"ended","Text":"background"}`)})
	for i := range 300 {
		add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: session.TurnID(fmt.Sprintf("t-%d", i)), Response: llm.Response{Output: []llm.Item{{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: fmt.Sprintf("c-%d", i), Name: "Read", Arguments: `{}`}}}}})
	}
	v, err := s.InspectBefore(0, 128)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.HistoryState.Attention) != 1 || v.HistoryState.Attention[0] != "Approve this" {
		t.Fatal("omitted attention lost", v.HistoryState.Attention)
	}
	prefix := v.History.WorkPrefix
	if prefix == nil || prefix.Entries != 301 || prefix.Tools != 300 || len(prefix.Turns) != 300 || len(prefix.Reports) != 1 || prefix.Reports[0] != "child" || prefix.Through != 303 {
		t.Fatalf("incorrect prefix: %+v", prefix)
	}
	// Loading further back must retain the totals for the same folded run.
	older, err := s.InspectBefore(v.History.Items[0].Sequence, 128)
	if err != nil {
		t.Fatal(err)
	}
	if older.History.WorkPrefix == nil || older.History.WorkPrefix.Tools != 300 || len(older.History.WorkPrefix.Turns) != 300 {
		t.Fatal("prefix totals depend on page")
	}
	prefix.Turns[0] = "mutated"
	prefix.Reports[0] = "mutated"
	v.HistoryState.Attention[0] = "mutated"
	again, err := s.InspectBefore(0, 128)
	if err != nil || again.History.WorkPrefix.Turns[0] != "t-0" || again.History.WorkPrefix.Reports[0] != "child" || again.HistoryState.Attention[0] != "Approve this" {
		t.Fatal("display metadata aliases Host", err)
	}
	add(sessionstore.ItemInput, inbox.Input{Kind: inbox.InputExternal, Payload: []byte(`"approved"`)})
	answered, err := s.InspectBefore(0, 128)
	if err != nil || len(answered.HistoryState.Attention) != 0 {
		t.Fatal("answered attention remains", err)
	}
}
