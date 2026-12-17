package tui

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestExportAndCopyIncludeForkedReplies(t *testing.T) {
	t.Parallel()
	const answer = "返答の本文\n次の行"
	dir := filepath.Join(t.TempDir(), "exports")
	f := conversationFixture("previous answer")
	add := func(text string) sessionstore.Sequence {
		seq := throughHistory(f) + 1
		record := sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostReply, Reply: &sessionstore.Reply{InputID: "user-1", Class: sessionstore.ReplyClassAnswer, Text: text}}
		f.view.History.Items = append(f.view.History.Items, host.HistoryItem{Sequence: seq, Kind: sessionstore.ItemHostRecord, Data: record})
		return seq
	}
	latest := add(answer)
	through := add("")
	ctx := t.Context()
	if got, err := LastResponseText(ctx, f, "s", through); err != nil || got != answer {
		t.Fatal("copy last", got, err)
	}
	path, err := ExportLastResponse(ctx, f, "s", through, dir)
	if err != nil || exportBody(t, path) != answer {
		t.Fatal("export last", err)
	}
	protected := add("api_key=synthetic-protected")
	if text, err := LastResponseText(ctx, f, "s", protected); text != "" || err == nil {
		t.Fatal("protected reply returned an older answer", text, err)
	}
	var safe *ExportError
	if path, err := ExportLastResponse(ctx, f, "s", protected, dir); path != "" || !errors.As(err, &safe) || safe.Code != "response_not_exportable" {
		t.Fatal("protected export", path, err)
	}
	p, err := loadExportPicker(ctx, f, "s", protected)
	if err != nil || len(p.Responses) != 2 || p.Responses[0].Sequence != latest || p.Responses[0].TurnNumber != 0 {
		t.Fatal("reply picker", p, err)
	}
	path, err = ExportResponse(ctx, f, "s", p.Responses[0], dir)
	if err != nil || exportBody(t, path) != answer {
		t.Fatal("export pick", err)
	}
	if path, err := ExportResponse(ctx, f, "s", ResponseChoice{Sequence: protected}, dir); path != "" || err == nil {
		t.Fatal("protected selection exported", path, err)
	}
	check := func(body string) {
		t.Helper()
		if strings.Count(body, answer) != 1 || strings.Index(body, "previous answer") < 0 || strings.Index(body, "previous answer") > strings.Index(body, answer) || strings.Contains(body, "synthetic-protected") {
			t.Fatal("incomplete or private conversation", body)
		}
	}
	path, err = ExportConversation(ctx, f, "s", protected, dir)
	if err != nil {
		t.Fatal(err)
	}
	check(exportBody(t, path))
	for _, picker := range []bool{true, false} {
		source, _, err := prepareConversationCopy(ctx, f, "s", protected, picker)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(source)
		source.Close()
		if err != nil {
			t.Fatal(err)
		}
		check(string(data))
	}
	f.view.History.Items = f.view.History.Items[latest-1 : latest]
	f.view.History.Items[0].Sequence = 1
	if body, err := ConversationText(ctx, f, "s", 1); err != nil || !strings.Contains(body, answer) {
		t.Fatal("reply-only conversation missing", err)
	}
}

func TestExportPagesSelectionAndLatestUseBoundedReads(t *testing.T) {
	t.Parallel()
	f := lazyFixture(350)
	ctx := t.Context()
	p, err := loadExportPicker(ctx, f, "s", 340)
	if err != nil || f.inspects != 0 || f.backwards != 1 || f.backwardItems != historyPageItems || len(p.Responses) != historyPageItems || !p.CopyOlder {
		t.Fatal("initial export read was not bounded", err)
	}
	if p.Responses[0].Sequence != 340 {
		t.Fatal("read beyond captured boundary")
	}
	p.Selection = len(p.Options) - 1
	for p.CopyOlder {
		p, err = loadOlderPublicPicker(ctx, f, "s", p, 1)
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(p.Responses) != 340 || len(p.Options) != 340 || p.Selection != historyPageItems+1 {
		t.Fatal("wrong page selection", p.Selection, len(p.Responses))
	}
	for i, choice := range p.Responses {
		if choice.Sequence != sessionstore.Sequence(340-i) {
			t.Fatal("page gap or overlap", i, choice)
		}
	}
	n := f.backwardItems
	if got, err := responseText(ctx, f, "s", p.Responses[120]); err != nil || got != "entry-0219" || f.backwardItems != n+1 {
		t.Fatal("chosen reread", got, err)
	}
	if got, err := LastResponseText(ctx, f, "s", 340); err != nil || got != "entry-0339" || f.inspects != 0 || f.backwardItems > n+1+historyPageItems {
		t.Fatal("latest reread", got, err)
	}
}

func TestCopyAdjacentSelectionsUseOneRequest(t *testing.T) {
	t.Parallel()
	f := lazyFixture(300)
	var selected []MessageChoice
	for i := 200; i > 100; i-- {
		selected = append(selected, MessageChoice{Sequence: sessionstore.Sequence(i)})
	}
	body, err := CopyMessagesText(t.Context(), f, "s", selected)
	if err != nil || f.backwards != 1 || f.backwardItems != 100 || strings.Count(body, "entry-") != 100 || !strings.HasPrefix(body, "## Agent\n\nentry-0100") || !strings.HasSuffix(body, "entry-0199") {
		t.Fatal("noncontiguous or repeated reads", f.backwards, f.backwardItems, err)
	}
}

type cappedSelectionReader struct{ *lazyHistoryClient }

func (r cappedSelectionReader) InspectBefore(ctx context.Context, id session.ID, before sessionstore.Sequence, limit int) (host.View, error) {
	return r.lazyHistoryClient.InspectBefore(ctx, id, before, min(2, limit))
}

func TestCopyShortPagePreservesWholeSelection(t *testing.T) {
	f := cappedSelectionReader{lazyFixture(10)}
	choices := []MessageChoice{{Sequence: 1}, {Sequence: 7}, {Sequence: 8}, {Sequence: 9}}
	got, err := CopyMessagesText(t.Context(), f, "s", choices)
	want, fullErr := CopyMessagesText(t.Context(), f.pagedTranscriptClient, "s", choices)
	if err != nil || fullErr != nil || got != want || strings.Count(got, "entry-") != 4 {
		t.Fatalf("short page lost selection: %q %v %v", got, err, fullErr)
	}
}

func TestCopyAndExportExcludeCompactionAcrossPages(t *testing.T) {
	t.Parallel()
	for _, legacy := range []bool{true, false} {
		ctx := t.Context()
		f := lazyFixture(200)
		f.view.History.Items[0] = host.HistoryItem{Sequence: 1, Kind: sessionstore.ItemTurn, Data: session.Turn{ID: "hidden", Type: session.TurnCompaction}}
		if !legacy {
			f.view.History.CopyContext = &host.HistoryCopyContext{InternalTurns: []session.TurnID{"hidden"}}
		}
		for i := 2; i < 200; i++ {
			item := &f.view.History.Items[i]
			response := item.Data.(sessionstore.ModelResponse)
			response.TurnID = "hidden"
			item.Data = response
		}
		if body, err := LastResponseText(ctx, f, "s", 200); err != nil || body != "entry-0001" {
			t.Fatal("latest", legacy, body, err)
		}
		p, err := loadExportPicker(ctx, f, "s", 200)
		if err != nil || len(p.Responses) != 1 || p.Responses[0].Sequence != 2 {
			t.Fatal("export picker included compaction", legacy, err)
		}
		choices, err := CopyChoices(ctx, f, "s", 200)
		if err != nil || len(choices) != 1 || choices[0].Sequence != 2 {
			t.Fatal("copy picker included compaction", legacy, err)
		}
		if body, err := CopyMessagesText(ctx, f, "s", []MessageChoice{{Sequence: 200}}); body != "" || err == nil {
			t.Fatal("copy compaction", legacy, err)
		}
		if body, err := responseText(ctx, f, "s", ResponseChoice{Sequence: 200}); body != "" || err == nil {
			t.Fatal("export compaction", legacy, err)
		}
		if (f.inspects > 0) != legacy {
			t.Fatal("wrong legacy fallback", legacy, f.inspects)
		}
	}
}

func TestExportBackwardGapAndCancellation(t *testing.T) {
	t.Parallel()
	f := lazyFixture(20)
	f.view.History.Items[19].Sequence = 21
	var safe *ExportError
	if text, err := LastResponseText(t.Context(), f, "s", 20); text != "" || !errors.As(err, &safe) || safe.Code != "history_unavailable" {
		t.Fatal("backward gap", text, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if p, err := loadExportPicker(ctx, f, "s", 20); p != nil || !errors.As(err, &safe) || safe.Code != "canceled" || f.backwards != 1 {
		t.Fatal("canceled picker", err)
	}
}

// The subscription may append another visible answer while a tail read is
// blocked. Events from that later snapshot must not replace the chosen answer.
func TestExportLatestDelayedReadSkipsPrivatePages(t *testing.T) {
	t.Parallel()
	f := lazyFixture(1)
	f.view.History.CopyContext = &host.HistoryCopyContext{}
	add := func(kind sessionstore.ItemKind, data any) {
		seq := sessionstore.Sequence(len(f.view.History.Items) + 1)
		f.view.History.Items = append(f.view.History.Items, host.HistoryItem{Sequence: seq, Kind: kind, Data: data})
	}
	private := sessionstore.ModelResponse{Response: llm.Response{Output: []llm.Item{
		{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Phase: "analysis", Text: "private analysis"}},
		{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleUser, Text: "synthetic user data"}},
	}}}
	for range 2*historyPageItems + 1 {
		add(sessionstore.ItemModelResponse, private)
	}
	through := throughHistory(f.pagedTranscriptClient)
	gate, entered := make(chan struct{}), make(chan struct{}, 4)
	f.gate, f.entered = gate, entered
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type result struct {
		text string
		err  error
	}
	done := make(chan result, 1)
	go func() { text, err := LastResponseText(ctx, f, "s", through); done <- result{text, err} }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("tail read never started")
	}
	f.mu.Lock()
	add(sessionstore.ItemHostRecord, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostReply, Reply: &sessionstore.Reply{InputID: "user-2", Class: sessionstore.ReplyClassAnswer, Text: "later reply"}})
	f.mu.Unlock()
	close(gate)
	select {
	case got := <-done:
		if got.err != nil || got.text != "entry-0000" || f.inspects != 0 || f.backwardItems != int(through) {
			t.Fatal("latest crossed boundary or exposed private text", got, f.inspects, f.backwardItems)
		}
	case <-ctx.Done():
		t.Fatal("tail read made no progress")
	}
	f.gate = nil
	f.view.History.Items[0] = host.HistoryItem{Sequence: 1, Kind: sessionstore.ItemModelResponse, Data: private}
	var safe *ExportError
	if body, err := LastResponseText(ctx, f, "s", through); body != "" || !errors.As(err, &safe) || safe.Code != "no_responses" {
		t.Fatal("private-only history", body, err)
	}
}

func TestExportLatestCancellationDuringRead(t *testing.T) {
	t.Parallel()
	f := lazyFixture(150)
	entered := make(chan struct{}, 1)
	f.gate, f.entered = make(chan struct{}), entered
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := LastResponseText(ctx, f, "s", 150); done <- err }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("tail read never started")
	}
	cancel()
	var safe *ExportError
	if err := <-done; !errors.As(err, &safe) || safe.Code != "canceled" || f.inspects != 0 {
		t.Fatal("cancellation retried or surfaced wrong error", err)
	}
}
