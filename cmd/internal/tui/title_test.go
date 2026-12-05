package tui

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// titleRows is a main agent with a working lead, the lead's working worker
// (a grandchild) and a finished child: three agents work.
func titleRows() []viewer.Row {
	return []viewer.Row{
		{ID: "jh", Runtime: viewer.RuntimeRunning},
		{ID: "lead", ParentID: "jh", Runtime: viewer.RuntimeRunning, ParentOperationStatus: operation.StatusAwaiting},
		{ID: "worker", ParentID: "lead", Runtime: viewer.RuntimeRunning, ParentOperationStatus: operation.StatusReady, Depth: 2},
		{ID: "done", ParentID: "jh", ParentOperationStatus: operation.StatusCompleted, Finish: &viewer.Finish{Status: "success"}},
	}
}

func TestTerminalTitleCountsWorkingAgentsAndWritesOnlyOnChange(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	s.ID, s.Version = "jh", 1
	u.Viewer = viewer.PanelSnapshot{Version: 1, Rows: titleRows()}
	var out capture
	var title terminalTitle
	step := func(want string) {
		t.Helper()
		before := out.String()
		if err := title.update(&out, s, u); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimPrefix(out.String(), before); got != want {
			t.Fatalf("wrote %q, want %q", got, want)
		}
	}
	step(titlePush + "\x1b]0;[3]jh\x07")
	step("")
	s.Version++ // a new snapshot, the same agents
	step("")
	u.Viewer.Version++
	u.Viewer.Rows[2].Finish = &viewer.Finish{Status: "success"}
	step("\x1b]0;[2]jh\x07")
	u.Viewer.Version++
	u.Viewer.Rows[1].ParentOperationStatus = operation.StatusCanceling // still counted, as in the dock
	step("")
	s.Connected = false
	s.Version++
	u.Viewer.Version++
	u.Viewer.Rows[1].Finish = &viewer.Finish{Status: "success"}
	step("") // unknown while disconnected: no "[1]" until the Session is read again
	s.Connected = true
	s.Version++
	step("\x1b]0;[1]jh\x07")

	// Every child also counts without a cached projection.
	s, u = idleSnapshot(), plainUI()
	s.ID = "jh"
	u.Viewer.Rows = titleRows()
	if got := windowTitle(s, u); got != "[3]jh" {
		t.Fatalf("title %q, want [3]jh", got)
	}
}

func TestTerminalTitleDropsControlCharactersFromSessionName(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	s.ID = "j\x1b]0;x\x07h\n\tz‮\u009c\u0085\xff"
	var out capture
	var title terminalTitle
	if err := title.update(&out, s, u); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), titlePush+"\x1b]0;[1]j]0;xh z�\x07"; got != want {
		t.Fatalf("wrote %q, want %q", got, want)
	}
}

func TestTerminalTitleRestoresOnlyAfterWriting(t *testing.T) {
	var out capture
	var unused terminalTitle
	if err := unused.restore(&out); err != nil || out.String() != "" {
		t.Fatalf("restored a title never written: %q %v", out.String(), err)
	}
	s, u := idleSnapshot(), plainUI()
	s.ID = "jh"
	var title terminalTitle
	if err := title.update(&out, s, u); err != nil {
		t.Fatal(err)
	}
	before := out.String()
	for range 2 {
		if err := title.restore(&out); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.TrimPrefix(out.String(), before); got != "\x1b]0;\x07"+titlePop {
		t.Fatalf("restore wrote %q", got)
	}
}

func TestRunNamesTheTabAndRestoresItOnExit(t *testing.T) {
	for _, exit := range []string{"detach", "cancel"} {
		t.Run(exit, func(t *testing.T) {
			f := newFake()
			keys := make(chan Key, 8)
			updates := make(chan struct{}, 1)
			out := &screenObserver{}
			var panel atomic.Pointer[viewer.PanelSnapshot]
			panel.Store(&viewer.PanelSnapshot{ParentID: "jh", Selected: "jh", Version: 1, Rows: titleRows()})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- Run(ctx, Config{Client: f, ID: "jh", Keys: keys, Output: out, Theme: &Theme{Plain: true},
					Size: func() (int, int) { return 150, 32 }, Updates: updates,
					Viewer: func(time.Time) viewer.PanelSnapshot { return *panel.Load() }})
			}()
			waitFor(t, func() bool { return strings.Contains(out.rawText(), "\x1b]0;[3]jh\x07") })
			// Typing repaints the screen; the agents stay the same.
			for _, text := range []string{"a", "b", "c"} {
				keys <- Key{Text: text}
			}
			waitFor(t, func() bool { return strings.Contains(out.text(), "abc") })
			if got := strings.Count(out.rawText(), titleStart); got != 1 {
				t.Fatalf("title written %d times without a change", got)
			}
			next := *panel.Load()
			next.Version, next.Rows = 2, titleRows()
			next.Rows[2].Finish = &viewer.Finish{Status: "success"}
			panel.Store(&next)
			updates <- struct{}{}
			waitFor(t, func() bool { return strings.Contains(out.rawText(), "\x1b]0;[2]jh\x07") })
			if exit == "detach" {
				keys <- Key{Name: "detach"}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			}
			raw := out.rawText()
			if !strings.HasSuffix(raw, "\x1b]0;\x07"+titlePop) || strings.Count(raw, titlePush) != 1 || strings.Count(raw, titlePop) != 1 || strings.Count(raw, titleStart) != 3 {
				t.Fatalf("title not restored once on %s: %q", exit, raw[max(0, len(raw)-200):])
			}
		})
	}
}
