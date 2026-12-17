package analysis

import (
	"encoding/json/v2"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func checkTreeReaderFixture(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func treeReaderConfig(t *testing.T, dir string, parent session.ID, handle operation.ID) subagent.ChildConfig {
	t.Helper()
	cfg := subagent.ChildConfig{Version: 1, ParentID: parent, ChildID: subagent.ChildID(parent, handle), OperationID: handle,
		Layer: "worker", Template: "worker-max", ReadyID: inbox.ID("ready:" + string(handle)), Task: "# Collect  measurements\nBody not a title",
		SessionDirectory: dir, Workspace: dir, Runtime: []byte(`{"Provider":{"provider":"opencode-go","model":{"id":"deepseek-v4.1-flash"}}}`),
		Policy: permission.Config{Tools: []string{"Finish"}}}
	checkTreeReaderFixture(t, cfg.Validate())
	return cfg
}

func treeReaderCreateChild(t *testing.T, store *localfile.Store, id session.ID, cfg subagent.ChildConfig) sessionstore.Snapshot {
	t.Helper()
	raw, err := json.Marshal(cfg)
	checkTreeReaderFixture(t, err)
	snapshot, err := store.CreateWithHostRecords(t.Context(), id, sessionstore.HostRecord{Version: 1, Kind: "configuration", Configuration: raw})
	checkTreeReaderFixture(t, err)
	return snapshot
}

func treeReaderStart(t *testing.T, store *localfile.Store, cfg subagent.ChildConfig) operation.Operation {
	t.Helper()
	spec, err := subagent.NewSpec(subagent.Plan{Version: 1, Action: "start", ParentID: cfg.ParentID, ChildID: cfg.ChildID,
		Template: cfg.Template, Text: cfg.Task, Configuration: &subagent.Template{Layer: cfg.Layer, Workspace: cfg.Workspace, Runtime: cfg.Runtime, Policy: cfg.Policy}})
	checkTreeReaderFixture(t, err)
	raw, err := json.Marshal(spec)
	checkTreeReaderFixture(t, err)
	payload, err := json.Marshal(inbox.ControlMessage{Mode: inbox.DispatchOperation,
		Parameters: inbox.OperationIntent{OperationID: string(cfg.OperationID), ToolName: "SubagentStart", Spec: raw}})
	checkTreeReaderFixture(t, err)
	input := inbox.Input{ID: inbox.ID(cfg.OperationID), Kind: inbox.InputControl, Payload: payload}
	checkTreeReaderFixture(t, store.AppendInput(t.Context(), cfg.ParentID, input))
	op, err := sessionstore.DecodeOperationIntent(input)
	checkTreeReaderFixture(t, err)
	state, err := operation.DecodeRemoteJobState(op)
	checkTreeReaderFixture(t, err)
	state.Handle, err = json.Marshal(subagent.Handle{Version: 1, ParentID: cfg.ParentID, ChildID: cfg.ChildID, OperationID: op.ID, Started: true})
	checkTreeReaderFixture(t, err)
	op.State, err = json.Marshal(state)
	checkTreeReaderFixture(t, err)
	checkTreeReaderFixture(t, store.SaveOperation(t.Context(), cfg.ParentID, op))
	return op
}

func treeReaderResponse(t *testing.T, store *localfile.Store, id session.ID, turn, prev session.TurnID, provider, model string, input, output int64) {
	t.Helper()
	checkTreeReaderFixture(t, store.AppendTurn(t.Context(), id, session.Turn{ID: turn, PreviousTurnID: prev, Type: session.TurnRegular}))
	checkTreeReaderFixture(t, store.AppendModelResponse(t.Context(), id, sessionstore.ModelResponse{TurnID: turn,
		Response: llm.Response{Provider: provider, Model: model, Usage: llm.Usage{InputTokens: input, OutputTokens: output}}}))
}

func TestTreeReaderAppendsPerRootAndSurvivesArchive(t *testing.T) {
	const main session.ID = "main"
	dir := t.TempDir()
	store, err := localfile.New(dir)
	checkTreeReaderFixture(t, err)
	root, err := store.Create(t.Context(), main)
	checkTreeReaderFixture(t, err)
	cfg := treeReaderConfig(t, dir, main, "start")
	op := treeReaderStart(t, store, cfg)
	child := treeReaderCreateChild(t, store, cfg.ChildID, cfg)
	treeReaderResponse(t, store, main, "head", "", "openai-codex", "gpt-6.2-sol", 10, 3)

	now := root.Session.CreatedAt.Add(time.Hour)
	reader := NewTreeReader(dir)
	read := func(r *TreeReader, id session.ID) TreeData {
		t.Helper()
		data, err := r.Read(t.Context(), id, now, []viewer.Row{{ID: main, Runtime: viewer.RuntimeRunning}}, nil)
		checkTreeReaderFixture(t, err)
		return data
	}
	equal := func(want, got TreeData) {
		t.Helper()
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("TreeReader result differs:\nwant %+v\n got %+v", want.Report, got.Report)
		}
	}
	first := read(reader, main).Report
	if first.Tree == nil || first.Tree.Partial || len(first.Tree.Sessions) != 2 || !first.Tree.Sessions[1].Observed ||
		len(first.Agents) != 1 || first.Agents[0].ParentStatus != operation.StatusReady || len(first.Turns) != 1 || first.Usage.Input != 10 {
		t.Fatalf("initial root and child projection: %+v", first)
	}

	treeReaderResponse(t, store, main, "tail", "head", "openai-codex", "gpt-6.2-sol", 20, 7)
	treeReaderResponse(t, store, cfg.ChildID, "worker", "", "opencode-go", "deepseek-v4.1-flash", 50, 11)
	finish, err := store.AppendHostRecordRecorded(t.Context(), cfg.ChildID, sessionstore.HostRecord{Version: 1, Kind: "finish",
		Finish: &sessionstore.FinishRecord{Version: 1, ModelTurnID: "worker", Result: sessionstore.FinishResult{Status: "completed", Summary: "synthetic result"}}})
	checkTreeReaderFixture(t, err)
	beforeCheckpoint := read(reader, main).Report
	if len(beforeCheckpoint.Agents) != 1 || beforeCheckpoint.Agents[0].ParentStatus != operation.StatusReady {
		t.Fatalf("finish item changed the canonical parent checkpoint: %+v", beforeCheckpoint.Agents)
	}
	// This checkpoint adds no history item: Read must follow the operation
	// stream even when neither the root nor the child's history advanced.
	op.Status = operation.StatusCompleted
	checkTreeReaderFixture(t, store.SaveOperation(t.Context(), main, op))
	after := read(reader, main)
	r := after.Report
	if r.Session != main || r.Tree == nil || r.Tree.Partial || len(r.Tree.Sessions) != 2 || len(r.Turns) != 2 || r.Turns[1].ID != "tail" ||
		!r.Usage.Known || r.Usage.Input != 30 || r.Usage.Output != 10 || !r.Elapsed.Known || r.Elapsed.Value != time.Hour {
		t.Fatalf("appended root report: %+v", r)
	}
	s := r.Tree.Sessions[1]
	wall := finish.RecordedAt.Sub(child.Session.CreatedAt)
	if s.ID != cfg.ChildID || s.ParentID != main || s.Handle != op.ID || !s.Observed || s.Layer != "worker" || s.LayerSource != "measured" ||
		s.Finish != "completed" || !s.StartedAt.Equal(child.Session.CreatedAt) || !s.EndedAt.Equal(finish.RecordedAt) ||
		!s.WallTime.Known || s.WallTime.Value != wall.Seconds() || len(s.Requests) != 1 || !s.Requests[0].Usage.Known ||
		s.Requests[0].Usage.Input != 50 || s.Requests[0].Usage.Output != 11 {
		t.Fatalf("appended child metrics: %+v", s)
	}
	if len(r.Agents) != 1 || !r.Agents[0].Observed || r.Agents[0].ParentStatus != operation.StatusCompleted || r.AgentCounts.Success != 1 {
		t.Fatalf("checkpoint-only update was lost: %+v", r.Agents)
	}
	if d := r.Dashboard; d == nil || !d.Wall.HasTurns || len(d.Usage) != 3 || len(d.Children) != 1 || d.Children[0].Title != "Collect measurements" ||
		d.Children[0].State != "ended" || d.Children[0].Result != "completed" ||
		!slices.ContainsFunc(d.Usage, func(u UsageSample) bool {
			return u.Session == cfg.ChildID && u.Usage.Input == 50 && u.Usage.Output == 11
		}) {
		t.Fatalf("root dashboard lost history or child evidence: %+v", d)
	}
	equal(after, read(NewTreeReader(dir), main))

	// The same session is a child in the cached main tree and an independent
	// root here; it must also retain its own root turns and timeline.
	standalone := read(reader, cfg.ChildID)
	if cr := standalone.Report; cr.Session != cfg.ChildID || cr.Tree.Partial || len(cr.Tree.Sessions) != 1 ||
		len(cr.Turns) != 1 || cr.Turns[0].ID != "worker" || !slices.ContainsFunc(cr.Timeline, func(e Event) bool { return e.Kind == "canonical finish" }) {
		t.Fatalf("child selected as root: %+v", cr)
	}
	equal(after, read(reader, main))

	moved, err := store.ArchiveChild(t.Context(), localfile.ArchiveEntry{ChildID: cfg.ChildID, ParentID: main, OperationID: op.ID, Status: op.Status})
	if err != nil || !moved {
		t.Fatalf("archive synthetic child: moved=%t, error=%v", moved, err)
	}
	equal(after, read(reader, main))
	equal(after, read(NewTreeReader(dir), main))
	equal(standalone, read(reader, cfg.ChildID))
}

func TestTreeReaderUnobservedMissingAndForgedChildren(t *testing.T) {
	const main session.ID = "main"
	dir := t.TempDir()
	store, err := localfile.New(dir)
	checkTreeReaderFixture(t, err)
	root, err := store.Create(t.Context(), main)
	checkTreeReaderFixture(t, err)
	forged := treeReaderConfig(t, dir, main, "a-forged")
	missing := treeReaderConfig(t, dir, main, "b-missing")
	treeReaderStart(t, store, forged)
	treeReaderStart(t, store, missing)
	// The record at the expected path has evidence, but its otherwise valid
	// handshake names a different parent and child identity.
	other := treeReaderConfig(t, dir, "other", forged.OperationID)
	treeReaderCreateChild(t, store, forged.ChildID, other)
	treeReaderResponse(t, store, forged.ChildID, "forged", "", "opencode-go", "deepseek-v4.1-flash", 999, 999)

	data, err := NewTreeReader(dir).Read(t.Context(), main, root.Session.CreatedAt.Add(time.Hour), nil, nil)
	checkTreeReaderFixture(t, err)
	r := data.Report
	if r.Tree == nil || !r.Tree.Partial || len(r.Tree.Sessions) != 3 || !r.Tree.Sessions[0].Observed || len(r.Agents) != 2 ||
		r.AgentCounts.Discovered != 2 || r.AgentCounts.Observed != 0 {
		t.Fatalf("unavailable descendants must be explicit and partial: %+v", r)
	}
	for i, cfg := range []subagent.ChildConfig{forged, missing} {
		s, a := r.Tree.Sessions[i+1], r.Agents[i]
		if s.ID != cfg.ChildID || s.ParentID != main || s.Handle != cfg.OperationID || s.Observed || len(s.Requests) != 0 ||
			s.WallTime.Known || s.WallTime.Unknown != 1 || a.ID != cfg.ChildID || a.Observed || a.Usage.Known || !a.Usage.Partial || a.Operations != nil {
			t.Fatalf("unproved child %q exposed history or fabricated measurements: session=%+v agent=%+v", cfg.ChildID, s, a)
		}
	}
	if d := r.Dashboard; d == nil || len(d.Usage) != 0 {
		t.Fatalf("unproved history exposed in dashboard usage: %+v", d)
	}
}

func TestTreeReaderKeepsPreviouslyObservedMissingPrefix(t *testing.T) {
	const main session.ID = "main"
	dir := t.TempDir()
	store, err := localfile.New(dir)
	checkTreeReaderFixture(t, err)
	root, err := store.Create(t.Context(), main)
	checkTreeReaderFixture(t, err)
	child := treeReaderConfig(t, dir, main, "child")
	treeReaderStart(t, store, child)
	treeReaderCreateChild(t, store, child.ChildID, child)
	leaf := treeReaderConfig(t, dir, child.ChildID, "leaf")
	treeReaderStart(t, store, leaf)
	treeReaderCreateChild(t, store, leaf.ChildID, leaf)
	treeReaderResponse(t, store, child.ChildID, "child-turn", "", "opencode-go", "deepseek-v4.1-flash", 50, 11)
	treeReaderResponse(t, store, leaf.ChildID, "leaf-turn", "", "opencode-go", "deepseek-v4.1-flash", 70, 17)
	now := root.Session.CreatedAt.Add(time.Hour)
	reader := NewTreeReader(dir)
	read := func() TreeData {
		t.Helper()
		data, err := reader.Read(t.Context(), main, now, nil, nil)
		checkTreeReaderFixture(t, err)
		return data
	}
	first := read()
	if tree := first.Report.Tree; tree.Partial || len(tree.Sessions) != 3 || !tree.Sessions[1].Observed || !tree.Sessions[2].Observed {
		t.Fatalf("fixture not fully observed: %+v", tree)
	}
	path, err := store.ResolveSessionPath(child.ChildID)
	checkTreeReaderFixture(t, err)
	checkTreeReaderFixture(t, os.Rename(path, path+".missing"))
	// The leaf still exists, but cannot be newly observed through a missing
	// parent. Its previous metrics and the edge stay visible as partial.
	missing := read().Report
	if tree := missing.Tree; !tree.Partial || len(tree.Sessions) != 3 || tree.Sessions[1].Observed || tree.Sessions[2].Observed ||
		!reflect.DeepEqual(tree.Sessions[1].Requests, first.Report.Tree.Sessions[1].Requests) ||
		!reflect.DeepEqual(tree.Sessions[2].Requests, first.Report.Tree.Sessions[2].Requests) || missing.AgentCounts.Observed != 0 {
		t.Fatalf("lost previously proved data or observed through a missing parent: %+v", tree)
	}
	checkTreeReaderFixture(t, os.Rename(path+".missing", path))
	if got := read(); !reflect.DeepEqual(got, first) {
		t.Fatalf("restored log changed its observed projection: %+v", got.Report.Tree)
	}
}

// Siblings are read together; their projections stay in start order, and
// unchanged children reuse their projected values on the next read.
func TestTreeReaderReadsSiblingsTogetherAndReusesUnchangedChildren(t *testing.T) {
	const main session.ID = "main"
	dir := t.TempDir()
	store, err := localfile.New(dir)
	checkTreeReaderFixture(t, err)
	root, err := store.Create(t.Context(), main)
	checkTreeReaderFixture(t, err)
	var children []session.ID
	for _, handle := range []operation.ID{"start-a", "start-b", "start-c", "start-d", "start-e"} {
		cfg := treeReaderConfig(t, dir, main, handle)
		treeReaderStart(t, store, cfg)
		treeReaderCreateChild(t, store, cfg.ChildID, cfg)
		treeReaderResponse(t, store, cfg.ChildID, "first", "", "opencode-go", "deepseek-v4.1-flash", int64(10*(len(children)+1)), 1)
		children = append(children, cfg.ChildID)
	}
	treeReaderResponse(t, store, main, "head", "", "openai-codex", "gpt-6.2-sol", 7, 3)
	now := root.Session.CreatedAt.Add(time.Hour)
	read := func(r *TreeReader) TreeData {
		t.Helper()
		data, err := r.Read(t.Context(), main, now, []viewer.Row{{ID: main, Runtime: viewer.RuntimeRunning}}, nil)
		checkTreeReaderFixture(t, err)
		return data
	}
	equal := func(want, got TreeData) {
		t.Helper()
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("TreeReader result differs:\nwant %+v\n got %+v", want.Report, got.Report)
		}
	}
	reader := NewTreeReader(dir)
	first := read(reader)
	sessions := first.Report.Tree.Sessions
	if len(sessions) != len(children)+1 {
		t.Fatalf("tree sessions = %d, want %d", len(sessions), len(children)+1)
	}
	for i, id := range children {
		s := sessions[i+1]
		if s.ID != id || !s.Observed || len(s.Requests) != 1 || s.Requests[0].Usage.Input != int64(10*(i+1)) {
			t.Fatalf("child %d out of order or not projected: %+v", i, s)
		}
	}
	equal(first, read(reader))
	equal(first, read(NewTreeReader(dir)))

	// Change some children and leave the others as they were.
	treeReaderResponse(t, store, children[1], "second", "first", "opencode-go", "deepseek-v4.1-flash", 100, 2)
	treeReaderResponse(t, store, children[3], "second", "first", "opencode-go", "deepseek-v4.1-flash", 200, 4)
	changed := read(reader)
	if s := changed.Report.Tree.Sessions; len(s[2].Requests) != 2 || len(s[4].Requests) != 2 || len(s[1].Requests) != 1 {
		t.Fatalf("appended child requests: %d %d %d", len(s[2].Requests), len(s[4].Requests), len(s[1].Requests))
	}
	if s := changed.Report.Tree.Sessions; s[2].Requests[1].Usage.Input != 100 || s[4].Requests[1].Usage.Input != 200 || changed.Report.Usage.Input != 7 {
		t.Fatalf("appended child usage: %+v %+v, root %d", s[2].Requests[1].Usage, s[4].Requests[1].Usage, changed.Report.Usage.Input)
	}
	equal(changed, read(NewTreeReader(dir)))
	equal(changed, read(reader))
}

func TestAnalysisScreenSnapshotIsolationAndRefresh(t *testing.T) {
	dir := t.TempDir()
	store, err := localfile.New(dir)
	checkTreeReaderFixture(t, err)
	root, err := store.Create(t.Context(), "main")
	checkTreeReaderFixture(t, err)
	_, err = store.Create(t.Context(), "other")
	checkTreeReaderFixture(t, err)
	cfg := treeReaderConfig(t, dir, "main", "start")
	treeReaderStart(t, store, cfg)
	treeReaderCreateChild(t, store, cfg.ChildID, cfg)
	treeReaderResponse(t, store, "main", "first", "", "openai-codex", "gpt-6.2-sol", 10, 3)
	at := root.Session.CreatedAt.Add(time.Hour)
	rows := []viewer.Row{{ID: cfg.ChildID, Runtime: viewer.RuntimeRunning, LastActivityAt: at}}
	reader := NewTreeReader(dir)
	read := func(id session.ID, view viewer.AnalysisView) TreeData {
		t.Helper()
		got, err := reader.ReadScreen(t.Context(), id, at, rows, nil, view)
		checkTreeReaderFixture(t, err)
		return got
	}
	full, err := reader.Read(t.Context(), "main", at, rows, nil)
	checkTreeReaderFixture(t, err)
	var first *screenSnapshot
	for _, name := range Views {
		if name == "Export" {
			continue
		}
		for _, raw := range []bool{false, true} {
			if raw && name != "Time" {
				continue
			}
			view := viewer.AnalysisView{View: name, Raw: raw, Snapshot: true}
			got := read("main", view)
			if !reflect.DeepEqual(full.Screen(view), got) {
				t.Fatalf("projection changed for %+v", view)
			}
			if first == nil {
				first = reader.sheet
			}
			if reader.sheet != first || first == nil {
				t.Fatal("did not share observation", name)
			}
		}
	}
	if len(first.data.Report.Tree.Sessions) != 0 || len(first.data.Report.Activities) != 0 {
		t.Fatal("export details retained")
	}
	treeReaderResponse(t, store, "main", "second", "first", "openai-codex", "gpt-6.2-sol", 20, 4)
	view := viewer.AnalysisView{View: "Turns", Snapshot: true}
	if len(read("main", view).Report.Turns) != 1 {
		t.Fatal("mixed observation times")
	}
	export, err := reader.ReadExport(t.Context(), "main", at, rows, nil)
	checkTreeReaderFixture(t, err)
	if len(export.Report.Turns) != 2 || len(export.Report.Tree.Sessions) != 2 {
		t.Fatal("export used cached sheet")
	}
	at = at.Add(time.Second)
	if len(read("main", view).Report.Turns) != 2 || reader.sheet == first {
		t.Fatal("new observation missed append")
	}
	newer := reader.sheet
	rows[0].LastActivityAt = at
	got := read("main", viewer.AnalysisView{View: "Agents", Snapshot: true})
	if reader.sheet == newer || !got.Report.Dashboard.Children[0].LastActivity.Equal(at) {
		t.Fatal("live hint lost")
	}
	if read("other", view).Report.Session != "other" {
		t.Fatal("shared across owners")
	}
}
