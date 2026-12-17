package viewer

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

func TestChildProgressHintsUseOnlyVisibleLineage(t *testing.T) {
	child := func(phase host.ModelPhase, until time.Time) host.ModelProgress {
		return host.ModelProgress{Children: map[session.ID]host.ModelProgress{
			"lead":   {Children: map[session.ID]host.ModelProgress{"worker": {Phase: phase, UsageRetryAt: until}}},
			"hidden": {Phase: phase},
		}}
	}
	visible := map[session.ID]bool{"lead": true, "worker": true}
	streaming, waiting := child(host.ModelStreaming, time.Time{}), child("", epoch)
	if got := changedChildren(streaming, streaming, visible); len(got) != 0 {
		t.Fatal(got)
	}
	for _, pair := range [][2]host.ModelProgress{{streaming, waiting}, {waiting, streaming}} {
		if got := changedChildren(pair[0], pair[1], visible); !slices.Equal(got, []session.ID{"worker"}) {
			t.Fatal(got)
		}
	}
	if got := changedChildren(host.ModelProgress{}, streaming, map[session.ID]bool{"lead": true}); !slices.Equal(got, []session.ID{"lead"}) {
		t.Fatal("revealed unknown descendant", got)
	}
	got := changedChildren(waiting, host.ModelProgress{}, visible)
	slices.Sort(got)
	if !slices.Equal(got, []session.ID{"lead", "worker"}) {
		t.Fatal("lost completion signal", got)
	}
}

func TestChildSchedulingPriorityStillCoversAllAndDeduplicates(t *testing.T) {
	var ids []session.ID
	for i := range 60 {
		ids = append(ids, session.ID(fmt.Sprintf("c-%02d", i)))
	}
	p := &Panel{parent: "root", topologyVisible: true, client: NewClient(nil, nil, nil)}
	p.hintChildren([]session.ID{ids[59], ids[59], "stale"})
	urgent, _ := p.scheduleChildren("root", ids, childPriority)
	if !slices.Equal(urgent, []session.ID{ids[59]}) {
		t.Fatal(urgent)
	}
	all := map[session.ID]bool{}
	for range 15 {
		p.hintChildren(ids[:12])
		batch, _ := p.scheduleChildren("selected", ids, 0)
		if len(batch) != 9 || batch[0] != "selected" {
			t.Fatal(batch)
		}
		for i, id := range batch {
			if slices.Contains(batch[:i], id) {
				t.Fatal("duplicate read", batch)
			}
			if i != 0 {
				all[id] = true
			}
		}
	}
	if len(all) != len(ids) {
		t.Fatal("starved", len(all))
	}
	p.hintChildren([]session.ID{"a", "a", "b"})
	got, _ := p.scheduleChildren("root", []session.ID{"a", "a", "b", "a", "b"}, 0)
	if len(got) != 2 || got[0] == got[1] {
		t.Fatal("duplicate retries", got)
	}
}

type childNoticeReader struct {
	*topologyReader
	scopes  chan string
	signals chan []session.ID
	calls   chan session.ID
	sets    chan []session.ID
	dropped chan struct{}
}

func (r *childNoticeReader) watchChildScope(ctx context.Context, key string, ready func(), changed func([]session.ID)) error {
	r.scopes <- key
	ready()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ids := <-r.signals:
			changed(ids)
		case <-r.dropped:
			return errors.New("dropped stream")
		}
	}
}
func (r *childNoticeReader) setVisibleChildren(_ context.Context, _ string, ids []session.ID) error {
	r.sets <- slices.Clone(ids)
	return nil
}
func (r *childNoticeReader) readVisibleChild(_ context.Context, _ string, id session.ID) (*childDisplay, error) {
	r.calls <- id
	return &childDisplay{Row: Row{ID: id, Runtime: RuntimeRunning}}, nil
}

func TestChildWatchImmediateBoundedAndMissedSignalsRecovered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		m := New(Options{DecodeChild: childDecoder})
		parent := view("root", "g1", 1)
		var active []session.ID
		for i := range 60 {
			id := session.ID(fmt.Sprintf("child-%02d", i))
			active = append(active, id)
			parent.Operations = append(parent.Operations, operation.Operation{ID: operation.ID(id), Type: "child", ToolName: string(id), Status: operation.StatusReady})
		}
		must(t, m.Replace("root", parent))
		r := &childNoticeReader{topologyReader: &topologyReader{}, scopes: make(chan string, 8), signals: make(chan []session.ID, 20), calls: make(chan session.ID, 256), sets: make(chan []session.ID, 8), dropped: make(chan struct{}, 1)}
		p := &Panel{client: NewClient(r, m, nil), parent: "root", ctx: ctx, cancel: cancel, updates: make(chan struct{}, 1), topologyWake: make(chan struct{}, 1), hintWake: make(chan struct{}, 1)}
		p.workers.Go(p.watchChildren)
		defer p.Close()
		p.SetTopologyVisible(true)
		synctest.Wait()
		if len(r.calls) != 8 || len(r.sets) != 1 || len(r.scopes) != 1 {
			t.Fatal("initial sweep", len(r.calls), len(r.sets))
		}
		first := <-r.scopes
		for range 8 {
			<-r.calls
		}
		start := time.Now()
		for range 10 {
			r.signals <- []session.ID{"child-59", "child-59", "unknown"}
		}
		synctest.Wait()
		time.Sleep(childDebounce)
		synctest.Wait()
		if len(r.calls) != 1 || <-r.calls != "child-59" {
			t.Fatal("missing or duplicate changed child")
		}
		t.Logf("last of 60 received in %v, with one targeted read", time.Since(start))
		r.signals <- active[40:55]
		synctest.Wait()
		time.Sleep(childDebounce)
		synctest.Wait()
		if len(r.calls) != childPriority-1 {
			t.Fatal("exceeded budget", len(r.calls))
		}
		for len(r.calls) > 0 {
			<-r.calls
		}
		time.Sleep(8 * time.Second)
		synctest.Wait()
		if !slices.Contains(drainChildCalls(r.calls), session.ID("child-39")) {
			t.Fatal("missed signal never recovered")
		}
		if len(r.sets) != 1 {
			t.Fatal("unchanged roster resent")
		}
		parent.Generation = "g2"
		must(t, m.Replace("root", parent))
		time.Sleep(time.Second)
		synctest.Wait()
		if len(r.scopes) != 1 || <-r.scopes == first || len(r.sets) != 2 {
			t.Fatal("did not replace scope on restart")
		}
		r.dropped <- struct{}{}
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		if len(r.scopes) != 1 || len(r.sets) != 3 {
			t.Fatal("did not reconnect dropped stream")
		}
		p.SetTopologyVisible(false)
		time.Sleep(time.Second)
		synctest.Wait()
		drainChildCalls(r.calls)
		p.hintChildren([]session.ID{"child-59"})
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(r.calls) != 0 {
			t.Fatal("hidden view still polling")
		}
	})
}

func drainChildCalls(ch chan session.ID) []session.ID {
	var ids []session.ID
	for len(ch) > 0 {
		ids = append(ids, <-ch)
	}
	return ids
}

func TestRemoteChildWatchLegacyFallback(t *testing.T) {
	var actions []string
	r := Remote{ParentID: "root", CallPages: func(_ context.Context, q jsontext.Value, consume func(jsontext.Value) error) error {
		var req extensionRequest
		must(t, json.Unmarshal(q, &req))
		actions = append(actions, req.Action)
		if req.Action == "child_scope.watch" {
			return consume(jsontext.Value(`{"Error":"unsupported_action"}`))
		}
		return consume(jsontext.Value(`{"ScopeReady":true}`))
	}}
	ready := false
	must(t, r.watchChildScope(t.Context(), "scope", func() { ready = true }, func([]session.ID) { t.Fatal("legacy notification") }))
	if !ready || !slices.Equal(actions, []string{"child_scope.watch", "child_scope"}) {
		t.Fatal(actions)
	}
}

func TestParentEventsPrioritizeContinuationAndSettleWithoutInput(t *testing.T) {
	m := New(SubagentOptions())
	v := view("parent", "g", 1)
	start := opFromSpec("orig", startSpec(t, "parent", t.TempDir()))
	start.Status = operation.StatusCompleted
	v.Operations = []operation.Operation{start}
	must(t, m.Replace("parent", v))
	id := subagent.ChildID("parent", start.ID)
	m.setChildDisplay(id, &childDisplay{Row: Row{ID: id, Finish: &Finish{Status: "success"}}})
	client := NewClient(&topologyReader{}, m, nil)
	p := &Panel{parent: "parent", client: client, topologyVisible: true}
	if len(p.refreshTargets()) != 0 {
		t.Fatal("settled child still polled")
	}
	spec, err := subagent.NewSpec(subagent.Plan{Version: 1, Action: "continue", Handle: start.ID, ParentID: "parent", Text: "another pass", Rework: 1})
	must(t, err)
	attempt := opFromSpec("follow-up", spec)
	failed := attempt
	failed.Status = operation.StatusFailed
	events := make(chan host.Event, 4)
	events <- host.Event{Kind: "operation", Generation: "g", Revision: 2, Operation: &attempt}
	events <- host.Event{Kind: "operation", Generation: "g", Revision: 2, Operation: &attempt}
	events <- host.Event{Kind: "operation", Generation: "g", Revision: 3, Operation: &failed}
	events <- host.Event{Kind: "stopped", Generation: "g", Revision: 4}
	notices := 0
	must(t, client.consume(t.Context(), "parent", host.Subscription{Events: events}, func(err error, ids ...session.ID) {
		must(t, err)
		notices++
		p.hintChildren(ids)
		targets, _ := p.planChildren(epoch, childPriority)
		got := row(t, m, id)
		switch notices {
		case 1:
			if !slices.Equal(targets, []session.ID{id}) || got.Finish != nil || got.ParentAttemptID != attempt.ID {
				t.Fatal("lost resumed attempt", targets, got)
			}
		case 2:
			if !slices.Equal(ids, []session.ID{id}) || len(targets) != 0 || got.ParentOperationStatus != operation.StatusFailed {
				t.Fatal("failure masked", ids, targets, got)
			}
		case 3:
			if len(ids) != 0 || len(targets) != 0 || got.ParentRuntime != RuntimeStopped {
				t.Fatal("stopped parent treated as active", got)
			}
		}
	}))
	if notices != 3 {
		t.Fatal("duplicate event or missing transition", notices)
	}
}
