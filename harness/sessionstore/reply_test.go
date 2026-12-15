package sessionstore_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func replyRecord(class string) sessionstore.HostRecord {
	return sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostReply, Reply: &sessionstore.Reply{
		InputID: "user-input-1", Class: class, Text: "受け取りました。作業の道に渡します。",
		Model: "claude-sonnet-4-5", Effort: llm.ReasoningEffortHigh, FirstTextMS: 120, TotalMS: 340,
		Usage: &llm.Usage{InputTokens: 10, OutputTokens: 5, CachedInputTokens: 3, CacheWriteInputTokens: 2},
	}}
}

// The reply record accepts exactly the four classifications the reply path
// writes, and refuses an empty InputID or any other class.
func TestReplyValidateClassesAndInputID(t *testing.T) {
	for _, class := range []string{sessionstore.ReplyClassAnswer, sessionstore.ReplyClassForward, sessionstore.ReplyClassStopMain, sessionstore.ReplyClassStopMainSub} {
		if err := replyRecord(class).Validate(); err != nil {
			t.Fatalf("class %q: %v", class, err)
		}
	}
	for _, class := range []string{"", "stop", "answer ", "ANSWER", "stop:all", "[answer]"} {
		if err := replyRecord(class).Validate(); err == nil {
			t.Fatalf("class %q was accepted", class)
		}
	}
	noInput := replyRecord(sessionstore.ReplyClassAnswer)
	noInput.Reply.InputID = ""
	if err := noInput.Validate(); err == nil {
		t.Fatal("empty InputID was accepted")
	}
	if err := (sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostReply}).Validate(); err == nil {
		t.Fatal("missing Reply payload was accepted")
	}
	carried := replyRecord(sessionstore.ReplyClassAnswer)
	carried.Kind = sessionstore.HostChildReview
	if err := carried.Validate(); err == nil {
		t.Fatal("Reply carried under another kind was accepted")
	}
	// Optional measurements may be absent; the record stays valid and the
	// absent fields stay absent through a round trip.
	bare := sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostReply, Reply: &sessionstore.Reply{
		InputID: "user-input-2", Class: sessionstore.ReplyClassForward, Text: "受け取りました。",
	}}
	if err := bare.Validate(); err != nil {
		t.Fatalf("bare reply: %v", err)
	}
	encoded, err := json.Marshal(bare)
	if err != nil {
		t.Fatal(err)
	}
	var round sessionstore.HostRecord
	if err := json.Unmarshal(encoded, &round); err != nil {
		t.Fatal(err)
	}
	if round.Reply == nil || round.Reply.Class != sessionstore.ReplyClassForward || round.Reply.Usage != nil {
		t.Fatalf("round trip = %+v", round.Reply)
	}
	// A full record round-trips through the canonical item encoding.
	item := sessionstore.Item{Kind: sessionstore.ItemHostRecord, Data: replyRecord(sessionstore.ReplyClassStopMain)}
	encoded, err = json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	var decoded sessionstore.Item
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	record, ok := decoded.Data.(sessionstore.HostRecord)
	if !ok || record.Kind != sessionstore.HostReply || record.Reply == nil || record.Reply.Class != sessionstore.ReplyClassStopMain || record.Reply.Effort != llm.ReasoningEffortHigh || record.Reply.Usage == nil || record.Reply.Usage.CacheWriteInputTokens != 2 {
		t.Fatalf("item round trip = %+v", decoded.Data)
	}
}
