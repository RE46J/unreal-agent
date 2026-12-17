package host

import (
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"testing"
)

func TestHistoryReplyMeterPreservesMeasurementsAndDropsInternalRounds(t *testing.T) {
	var s Session
	var seq sessionstore.Sequence
	appendItem := func(kind sessionstore.ItemKind, item any) {
		seq++
		s.indexHistoryItem(sessionstore.Item{Kind: kind, Sequence: seq, Data: item})
	}
	add := func(id session.TurnID, input, read int64, tool bool, unknown ...llm.UsageField) {
		response := llm.Response{Model: "m", Usage: llm.Usage{InputTokens: input, CachedInputTokens: read, OutputTokens: 8, Unknown: unknown},
			Generation: &llm.GenerationStatistics{Source: "client_clock", DurationMicros: 2_000_000}}
		if tool {
			response.Output = []llm.Item{{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "a", Name: "Read"}}}
		}
		appendItem(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: id, Response: response})
	}
	add("one", 100, 50, false)
	h := &s.historyState
	if len(h.Generations) != 1 || h.Replies.Input != 100 || h.Replies.Read != 50 || h.Generations[0].Tokens.Input != 100 || h.Generations[0].Tokens.Output != 8 {
		t.Fatal(h)
	}
	add("two", 500, 400, true)
	appendItem(sessionstore.ItemTurn, session.Turn{ID: "internal", Type: session.TurnCompaction})
	add("internal", 1000, 100, false)
	if len(h.Generations) != 1 || h.Replies.Pending.Input != 500 || h.Replies.Input != 100 {
		t.Fatal("tool or internal round advanced the completed sample", h)
	}
	add("three", 300, 300, false)
	if len(h.Generations) != 2 || h.Replies.Input != 800 || h.Replies.Read != 700 || h.Generations[1].Tokens.Input != 300 || h.Generations[1].Tokens.Output != 16 || h.Generations[1].DurationMicros != 4_000_000 {
		t.Fatal(h)
	}
	if h.CacheTotal.InputTokens != 1900 || h.CacheTotal.CachedInputTokens != 850 || h.UsageResponses != 4 {
		t.Fatal("analysis counters changed", h)
	}
	add("four", 200, 0, true, llm.UsageCachedInput)
	add("five", 90, 30, false)
	if h.Replies.Input != 0 || h.Replies.Read != 0 {
		t.Fatal("missing counters became zero hits", h)
	}
	add("six", 40, 20, true)
	appendItem(sessionstore.ItemInput, inbox.Input{Kind: inbox.InputControl, Payload: []byte(`{"Mode":"interrupt"}`)})
	if h.Replies.Pending.Input != 0 {
		t.Fatal("interrupted reply leaked into next answer", h)
	}
}
