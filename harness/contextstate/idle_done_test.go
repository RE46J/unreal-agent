package contextstate

import (
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/record"
)

// A child's notice of work the harness accepted leaves one row while the
// parent is not running, until the parent's response reads that child's report.
func TestDoneWhileIdleKeepsARowUntilTheParentReadsTheReport(t *testing.T) {
	report := record.Address{Session: "events", Kind: record.ChildReport, Handle: "worker", Offset: 0}.Locator()
	var p Projection
	apply := func(n int, kind EventKind, v any) {
		t.Helper()
		event := fixtureEvent(t, n, kind, v)
		event.Record = record.Item("events", uint64(n))
		if err := p.Apply(event); err != nil {
			t.Fatal(err)
		}
	}
	apply(1, SessionChanged, Session{ID: "events"})
	apply(2, ChildChanged, ChildUpdate{Child: Child{Handle: "worker", State: ChildFinished, Title: "fixture", Accept: AcceptAccepted, ReviewedBy: "harness"}})
	apply(3, IdleDoneAdded, IdleDone{Handle: "worker", Title: "fixture", Line: `Child worker "fixture" passed the machine check and the harness accepted it`, Report: report})

	state := p.State.Render(0)
	row, ok := state.DoneWhileIdle.Current["worker"]
	if !ok || row.Handle != "worker" || row.Title != "fixture" || row.Line == "" || row.Report != report {
		t.Fatalf("done_while_idle lost the notice: %+v", state.DoneWhileIdle)
	}
	if state.DoneWhileIdle.Processed.Count != 0 {
		t.Fatalf("unread row was consumed: %+v", state.DoneWhileIdle)
	}
	// An accepted child settles at once; the window keeps its compact row and
	// with it who accepted the work.
	window := p.State.RenderWindow(0)
	if row := window.DoneWhileIdle.Current["worker"]; row.Handle != "worker" || row.Line == "" {
		t.Fatalf("window state dropped an unread row: %+v", window.DoneWhileIdle)
	}
	if child := window.Children.Current["worker"]; child.Accept != AcceptAccepted || child.ReviewedBy != "harness" {
		t.Fatalf("child row lost its review author: %+v", child)
	}

	apply(4, ChildReportSeen, "worker")
	state = p.State.Render(0)
	if len(state.DoneWhileIdle.Current) != 0 || state.DoneWhileIdle.Processed.Count != 1 {
		t.Fatalf("reading the report kept the row: %+v", state.DoneWhileIdle)
	}
	if state.DoneWhileIdle.Processed.Locator != "rec:events/context/done_while_idle" {
		t.Fatalf("processed rows need their L3 index locator: %+v", state.DoneWhileIdle.Processed)
	}
	if _, indexed := state.ProcessedSlots()["done_while_idle"]; !indexed {
		t.Fatal("done_while_idle is missing from the L3 index slots")
	}
	if raw := stateBytes(t, state); !strings.Contains(string(raw), `"done_while_idle"`) {
		t.Fatalf("state show has no done_while_idle member: %s", raw)
	}

	// A replay of the same events keeps one row and no second acknowledgement.
	replayed := reduceEvents(t, []Event{
		fixtureEvent(t, 1, SessionChanged, Session{ID: "events"}),
		fixtureEvent(t, 2, ChildChanged, ChildUpdate{Child: Child{Handle: "worker", State: ChildFinished}}),
		fixtureEvent(t, 3, IdleDoneAdded, IdleDone{Handle: "worker", Line: "accepted"}),
	})
	if len(replayed.State.DoneWhileIdle.Current) != 1 || replayed.State.DoneWhileIdle.Processed.Count != 0 {
		t.Fatalf("replay changed the unread row: %+v", replayed.State.DoneWhileIdle)
	}
	twice := reduceEvents(t, []Event{
		fixtureEvent(t, 1, SessionChanged, Session{ID: "events"}),
		fixtureEvent(t, 2, IdleDoneAdded, IdleDone{Handle: "worker", Line: "accepted"}),
		fixtureEvent(t, 2, IdleDoneAdded, IdleDone{Handle: "worker", Line: "accepted"}),
		fixtureEvent(t, 3, ChildReportSeen, "worker"),
		fixtureEvent(t, 3, ChildReportSeen, "worker"),
	})
	if len(twice.State.DoneWhileIdle.Current) != 0 || twice.State.DoneWhileIdle.Processed.Count != 1 {
		t.Fatalf("repeating an event changed the slot: %+v", twice.State.DoneWhileIdle)
	}
}
