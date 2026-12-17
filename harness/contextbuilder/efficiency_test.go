package contextbuilder

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRepeatedPageUsesOnlyVisibleSuccessfulEvidence(t *testing.T) {
	f := newContextFixture(t, "openai-codex", contextengine.Config{})
	f.b.SetWindowSource("fixture", nil)
	f.user(t, "start", "Review the evidence.")
	page := strings.Repeat("a full page of evidence ", 300)
	add := func(id, name, args, text string, status operation.Status) {
		tid := session.TurnID(id)
		f.item(t, sessionstore.ItemTurn, session.Turn{ID: tid, Type: session.TurnRegular})
		f.item(t, sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: tid, Response: llm.Response{Output: []llm.Item{fixtureCall(id, name, args)}}})
		f.sequence++
		f.b.SetHistoryItem(sessionstore.Item{Sequence: f.sequence, Kind: sessionstore.ItemToolCallStatus, Data: sessionstore.ToolCallStatus{TurnID: tid, CallID: id, Operations: []operation.Operation{{Status: status}}}})
		f.b.AddToolResult(id, []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: text}}, false)
	}
	args := "{\"locator\":\"rec:fixture/1\"}"
	add("a", "RecordShow", args, page, operation.StatusCompleted)
	cut := f.b.lastUnit
	before := f.b.estimateRequest()
	add("b", "RecordShow", args, page, operation.StatusCompleted)
	if growth := f.b.estimateRequest() - before; growth > 250 {
		t.Fatalf("duplicate page added %d tokens", growth)
	}
	add("c", "RecordShow", args, page+"changed", operation.StatusCompleted)
	add("d", "RecordShow", args, page, operation.StatusFailed)
	add("e", "read", args, page, operation.StatusCompleted)
	add("f", "RecordShow", "{}", page, operation.StatusCompleted)
	check := func(ref string) {
		t.Helper()
		got := map[string]string{}
		for _, v := range f.b.deriveItems() {
			if r, ok := v.Data.(llm.ToolResult); ok {
				got[r.CallID] = r.Output[0].Value
			}
		}
		if !strings.Contains(got["b"], ref) || got["c"] != page+"changed" || got["d"] != page || got["e"] != page || got["f"] != page {
			t.Fatalf("incorrect page projection: %d receipts, second %d bytes, expected %d", len(got), len(got["b"]), len(ref))
		}
	}
	check("First receipt: rec:fixture/4")
	if u, _ := f.b.engine.ResolveUnit(cut); u.Item.Data.(llm.ToolResult).Output[0].Value != page {
		t.Fatal("canonical evidence changed")
	}
	f.b.forgetProjection()
	f.b.window.through = cut
	check(page)
}

func TestCompactWindowRetainsUnreadAndIndexedSettledChildren(t *testing.T) {
	f := newContextFixture(t, "openai-codex", contextengine.Config{})
	var s contextstate.State
	s.Children.Settled = map[string]contextstate.ChildSummary{"old": {State: contextstate.ChildFinished}, "pending": {State: contextstate.ChildFinished, ReviewedBy: "harness"}}
	for i := range 160 {
		s.Children.Settled[fmt.Sprint("old-", i)] = contextstate.ChildSummary{Title: strings.Repeat("old report", 10), State: contextstate.ChildFinished, LastEvent: record.Item("fixture", uint64(i+2))}
	}
	s.Children.Processed.Count = 162
	s.DoneWhileIdle.Current = map[string]contextstate.IdleDone{"pending": {Handle: "pending"}}
	s.Children.Current = map[string]contextstate.Child{"active": {State: contextstate.ChildRunning}}
	s.Decisions = map[string]contextstate.Decision{"latest": {Decision: "keep source", Locator: record.Item("fixture", 1)}}
	f.b.SetWindowSource("fixture", func(context.Context) (contextstate.State, sessionstore.Sequence, error) { return s, 1, nil })
	w, _, err := f.b.windowState(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	item, _, err := f.b.fitWindowState(w, "session", 2000)
	if err != nil {
		t.Fatal(err)
	}
	_, data, _ := strings.Cut(contextengine.Text(item), "\n")
	w = contextstate.State{}
	if err = json.Unmarshal([]byte(data), &w); err != nil {
		t.Fatal(err)
	}
	if len(w.Children.Current) < 3 || len(w.Children.Current) >= 163 || w.Children.Current["pending"].ReviewedBy != "harness" || w.Children.Current["active"].State != contextstate.ChildRunning || w.Children.Processed.Locator != "rec:fixture/context/children" || w.Decisions["latest"].Decision != "keep source" || len(s.Children.Settled) != 162 {
		t.Fatal(err, w.Children)
	}
}

func TestIdleRebuildOnNextRequestOnly(t *testing.T) {
	for _, minutes := range []int{0, 30, 90} {
		f := newContextFixture(t, "openai-codex", contextengine.Config{WindowThresholdTokens: 10000, L2TargetTokens: 1000, CacheRewarmMinutes: minutes})
		f.b.SetWindowSource("fixture", nil)
		var records []sessionstore.ContextRecord
		persist := windowRecorder(t, f, &records)
		f.user(t, "start", "First")
		if err := f.b.PrepareContext(t.Context(), persist, false); err != nil {
			t.Fatal(err)
		}
		f.turn(t, "work", "work", strings.Repeat("x", 27000))
		f.user(t, "next", "Next request")
		f.b.source.RecordedAt = f.b.lastResponseAt.Add(44 * time.Minute)
		for range 2 {
			if err := f.b.PrepareContext(t.Context(), persist, false); err != nil {
				t.Fatal(err)
			}
		}
		n := 1
		if minutes == 30 {
			n++
		}
		if len(records) != n || n == 2 && (!slices.Contains(records[1].Window.Causes, "after_idle") || records[1].Window.AfterTokens >= records[1].Window.BeforeTokens) {
			t.Fatalf("interval %d: %d windows", minutes, len(records))
		}
	}
}
