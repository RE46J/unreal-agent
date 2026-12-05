package viewer

import (
	"strings"
	"sync"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestViewerMemoryProjectionUpdateAndReplace(t *testing.T) {
	m := New(Options{RecentLimit: 1, DecodeChild: childDecoder})
	p := &Panel{client: NewClient(nil, m, nil)}
	v := parentView(operation.StatusReady)
	v.Operations[0].State = []byte(`"` + strings.Repeat("x", 512) + `"`)
	must(t, m.Replace("parent", v))
	must(t, m.Replace("child", view("child", "child-generation", 1, input(1, "memory-test"))))
	initial := p.MemorySnapshot()
	if initial.Projections != 2 || initial.RecentItems != 1 || initial.Operations != 1 || initial.ChildPlanSlots != 1 || initial.OperationRawCapacityBytes < 514 || initial.ProjectionBytes <= initial.OperationRawCapacityBytes {
		t.Fatalf("initial projections: %+v", initial)
	}

	var reader sync.WaitGroup
	reader.Go(func() {
		for range 1000 {
			observed := p.MemorySnapshot()
			if observed.Projections != 2 || observed.Operations < 0 || observed.OperationRawCapacityBytes < 0 {
				t.Errorf("invalid concurrent gauges: %+v", observed)
				return
			}
		}
	})
	defer reader.Wait()
	op := v.Operations[0]
	op.State = []byte(`null`)
	must(t, m.Apply("parent", host.Event{Kind: "operation", Operation: &op, Generation: v.Generation, Revision: 2}))
	short := p.MemorySnapshot()
	if short.Operations != initial.Operations || short.OperationRawCapacityBytes >= initial.OperationRawCapacityBytes || short.ProjectionBytes >= initial.ProjectionBytes {
		t.Fatalf("Operation update did not retire old capacity: %+v", short)
	}
	must(t, m.AppendPage("child", 1, view("child", "child-generation", 2, input(2, "recent replacement"))))
	if got := p.MemorySnapshot(); got.RecentItems != 1 {
		t.Fatalf("ring overwrite should not grow recent items: %+v", got)
	}
	fork := host.HistoryItem{Sequence: 1, Kind: sessionstore.ItemFork, Data: sessionstore.Fork{}}
	must(t, m.Apply("parent", host.Event{Kind: "item", Generation: v.Generation, Revision: 3, Item: &fork}))
	if got := p.MemorySnapshot(); got.Operations != 0 || got.ChildPlanSlots != 0 || got.OperationRawCapacityBytes != 0 {
		t.Fatalf("fork left prior Operation capacity: %+v", got)
	}
	must(t, m.Replace("child", view("child", "new-generation", 1)))
	if got := p.MemorySnapshot(); got.Projections != 2 || got.RecentItems != 1 {
		t.Fatalf("epoch replacement did not retire old recent item: %+v", got)
	}
	p.setTranscriptLocked(&host.HistoryPage{Items: make([]host.HistoryItem, 1, 4)}, "parent", 0)
	old := p.Snapshot(epoch)
	p.setTranscriptLocked(&host.HistoryPage{Items: make([]host.HistoryItem, 1, 2)}, "parent", 1)
	if got := p.MemorySnapshot(); got.TranscriptItemSlots != 2 {
		t.Fatalf("panel retained a replaced page before the next snapshot: %+v", got)
	}
	if old.Transcript == nil || len(old.Transcript.Items) != 1 {
		t.Fatal("replacing the panel page invalidated a snapshot still in use")
	}
	p.setTranscriptLocked(nil, "", 0)
	if got := p.MemorySnapshot(); got.TranscriptItemSlots != 0 {
		t.Fatalf("cleared panel retained a transcript page: %+v", got)
	}
}
