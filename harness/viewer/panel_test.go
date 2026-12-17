package viewer

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestPanelSelectionPagingAndStableRetry(t *testing.T) {
	controls := &fakeControls{}
	c := controlClient(t, controls)
	child := view("child", "", 0, input(1, "saved-message"))
	child.History.More = true
	next := view("child", "", 0, input(2, "second"))
	c.Reader = &fakeReader{pages: map[sessionstore.Sequence]host.View{0: child, 1: next}}
	p := &Panel{client: c, parent: "parent", updates: make(chan struct{}, 1)}
	text, ok := p.Command(t.Context(), "/child child")
	if !ok || !strings.Contains(text, "Selected") || c.Model.Selected() != "child" {
		t.Fatal(text)
	}
	for _, command := range []string{"/child-history 0 1", "/child-next"} {
		text, ok = p.Command(t.Context(), command)
		if !ok || !strings.Contains(text, "History next=") {
			t.Fatal(text)
		}
	}
	if p.transcript.NextAfter != 2 {
		t.Fatal("page cursor did not advance")
	}
	projection := p.Snapshot(time.Now())
	if projection.ParentID != "parent" || projection.Selected != "child" || projection.Transcript == nil || projection.TranscriptAfter != 1 || projection.Transcript.NextAfter != 2 {
		t.Fatalf("structured projection lost paging/selection: %+v", projection)
	}
	redraw := p.Snapshot(time.Now())
	if redraw.Version != projection.Version || redraw.Transcript == nil || &redraw.Transcript.Items[0] != &projection.Transcript.Items[0] {
		t.Fatal("an unchanged page was decoded again for redraw")
	}
	projection.Transcript.Items = nil
	projection.Rows[0].Operations = nil
	if len(p.transcript.Items) == 0 {
		t.Fatal("frontend snapshot mutated panel history")
	}
	controls.err = errors.New("connection lost")
	if text, ok = p.Command(t.Context(), "/child-send ask parent"); ok {
		t.Fatal("people must not steer a child directly", text)
	}
	text, ok = p.Command(t.Context(), "/child-cancel no longer needed")
	if !ok || !strings.Contains(text, "/child-retry") || len(controls.calls) != 1 {
		t.Fatal(text)
	}
	controls.err = nil
	text, ok = p.Command(t.Context(), "/child-retry")
	if !ok || !strings.Contains(text, "child に停止を依頼しました") || len(controls.calls) != 2 || controls.calls[0] != controls.calls[1] {
		t.Fatal("retry changed input", text)
	}
	rendered := p.Render(100, 40)
	if !strings.Contains(rendered, "runtime: unknown") || !strings.Contains(rendered, "History next=2") {
		t.Fatal(rendered)
	}
	for _, line := range strings.Split(p.Render(24, 12), "\n") {
		if len([]rune(line)) > 24 {
			t.Fatal("panel exceeded width")
		}
	}
	if _, ok = p.Command(t.Context(), "/unrelated"); ok {
		t.Fatal("panel consumed unrelated command")
	}
}
func TestChildControlRejectsMisleadingTargetsAndDefiniteFailures(t *testing.T) {
	controls := &fakeControls{}
	c := controlClient(t, controls)
	p := &Panel{client: c, parent: "parent", updates: make(chan struct{}, 1)}
	if err := c.Model.Select("child"); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"/child-resume OTHER", "/child-next OTHER", "/child-retry OTHER"} {
		if text, ok := p.Command(t.Context(), line); !ok || !strings.HasPrefix(text, "usage:") || len(controls.calls) != 0 {
			t.Fatalf("%s: %q", line, text)
		}
	}
	controls.err = &ExtensionError{Code: "conflict"}
	if text, _ := p.Command(t.Context(), "/child-resume"); strings.Contains(text, "/child-retry") || !strings.Contains(text, "child") {
		t.Error(text)
	}
	p.Command(t.Context(), "/child-retry")
	if len(controls.calls) != 1 {
		t.Fatal("retried a definite refusal")
	}
	if text, _ := p.Command(t.Context(), "/children"); !strings.Contains(text, "/view orchestration") {
		t.Fatal(text)
	}
}

func TestPanelCloseJoinsObservationOnly(t *testing.T) {
	reader := &fakeReader{subscriptions: []host.Subscription{{Initial: view("parent", "g", 0), Events: make(chan host.Event)}}}
	client := NewClient(reader, New(Options{}), nil)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	p := NewPanel(ctx, "parent", client)
	select {
	case <-p.Updates():
	case <-ctx.Done():
		t.Fatal("no initial panel update")
	}
	p.Close()
	reader.mu.Lock()
	calls, canceled := reader.subscribed, reader.canceled
	reader.mu.Unlock()
	if calls != 1 || canceled != 1 {
		t.Fatal("panel leaked subscription")
	}
	if row(t, client.Model, "parent").Runtime != RuntimeUnknown {
		t.Fatal("closed panel claimed live ownership")
	}
}
func TestTransientProgressNeverAddsUsageOrCanonicalActivity(t *testing.T) {
	m := New(Options{})
	must(t, m.Replace("s", view("s", "g", 0)))
	for i := uint64(1); i <= 3; i++ {
		must(t, m.Apply("s", host.Event{Generation: "g", Revision: i, Kind: "progress", Progress: &host.Progress{Epoch: 1, Attempt: i, Text: "draft which is retried"}}))
	}
	got := row(t, m, "s")
	if got.NeedsResync || got.Activity != "" || got.Usage.Known || got.Cursor != 0 {
		t.Fatalf("%+v", got)
	}
	must(t, m.Apply("s", host.Event{Generation: "g", Revision: 4, Kind: "item", Item: ptr(response(1, "final", 10, 2))}))
	if row(t, m, "s").Usage.Input != 10 {
		t.Fatal("final accounting missing")
	}
}

func TestPanelTerminalColumnBounds(t *testing.T) {
	if got := short(strings.Repeat("a", 159) + "érest"); got != strings.Repeat("a", 159)+"..." {
		t.Fatalf("activity split grapheme: %q", got)
	}
	if strings.ContainsAny(SafeText("\u200e\u200f\u061c\u202e\u2066"), "\u200e\u200f\u061c\u202e\u2066") {
		t.Fatal("bidi control escaped viewer sanitization")
	}
	for _, text := range []string{"日本語の表示", "👩‍💻🙂👨‍👩‍👧‍👦", "ééé"} {
		for _, width := range []int{1, 2, 3, 8} {
			clipped := clipLine(text, width)
			if uniseg.StringWidth(clipped) > width || !strings.HasPrefix(text, clipped) {
				t.Fatalf("width=%d text=%q clipped=%q", width, text, clipped)
			}
			if strings.HasSuffix(clipped, "e") || strings.HasSuffix(clipped, "\u200d") {
				t.Fatalf("split grapheme: %q", clipped)
			}
		}
	}
	c := controlClient(t, &fakeControls{})
	p := &Panel{client: c, parent: "parent", updates: make(chan struct{}, 1)}
	for _, width := range []int{1, 2, 24} {
		for _, line := range strings.Split(p.Render(width, 12), "\n") {
			if uniseg.StringWidth(line) > width {
				t.Fatalf("panel width=%d line=%q", width, line)
			}
		}
	}
	empty := &Panel{client: NewClient(nil, New(Options{}), nil)}
	if uniseg.StringWidth(empty.Render(2, 1)) > 2 {
		t.Fatal("loading panel exceeded width")
	}
}

// A history response can return after the frontend selected another child.
type panelBlockedHistory struct {
	*fakeReader
	started, release chan struct{}
}

func (r *panelBlockedHistory) childHistory(ctx context.Context, id session.ID, after sessionstore.Sequence, _ int) (host.HistoryPage, error) {
	close(r.started)
	select {
	case <-ctx.Done():
		return host.HistoryPage{}, ctx.Err()
	case <-r.release:
		return view(id, "g", 1, input(after+1, "retired-page")).History, nil
	}
}

func TestPanelDoesNotCacheHistoryAfterLeavingSelection(t *testing.T) {
	c := controlClient(t, &fakeControls{})
	must(t, c.Model.Select("child"))
	r := &panelBlockedHistory{fakeReader: &fakeReader{}, started: make(chan struct{}), release: make(chan struct{})}
	c.Reader = r
	p := &Panel{client: c, parent: "parent", updates: make(chan struct{}, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Command(t.Context(), "/child-history")
	}()
	<-r.started
	if text, _ := p.Command(t.Context(), "/child parent"); text != "Selected parent" {
		t.Fatal(text)
	}
	close(r.release)
	<-done
	if got := p.Snapshot(epoch); got.Selected != "parent" || got.Transcript != nil || p.MemorySnapshot().TranscriptItemSlots != 0 {
		t.Fatalf("hidden child's response occupied the panel page: %+v", got)
	}
}
