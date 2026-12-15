package testsession

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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
)

// FooterUsageFixture is a settled tree for the footer's spend and
// subscription readers: the root "main" starts old, lead, pending, live and
// today, and lead starts worker. Every charge, Claude request and window
// precedes the spend cutoff of Now, except today's latest response, which
// falls on Now's day. The caller decides which children to archive.
type FooterUsageFixture struct {
	Root     session.ID
	Children map[string]session.ID // by start handle
	Parents  map[string]session.ID // by start handle
	Now      time.Time
}

// FooterArchived are the children that ArchiveFooterUsageTree publishes.
var FooterArchived = []string{"lead", "old", "today", "worker"}

// ArchiveFooterUsageTree archives every child but live, children before
// their parents as their parents do once they settle. Pending's index is
// left unpublished, as in an archive that a Host has not finished.
func ArchiveFooterUsageTree(tb testing.TB, store *localfile.Store, directory string, f FooterUsageFixture) {
	tb.Helper()
	for _, handle := range []string{"worker", "lead", "old", "today", "pending"} {
		e := localfile.ArchiveEntry{ChildID: f.Children[handle], ParentID: f.Parents[handle], OperationID: operation.ID(handle), Status: operation.StatusCompleted}
		if moved, err := store.ArchiveChild(tb.Context(), e); err != nil || !moved {
			tb.Fatalf("archive %s: moved=%t, error=%v", handle, moved, err)
		}
	}
	name := string(f.Children["pending"]) + ".json"
	if err := os.Rename(filepath.Join(directory+"-archive", "index", name), filepath.Join(directory+"-archive", "pending", name)); err != nil {
		tb.Fatal(err)
	}
}

// ScrambleRecord overwrites a record in place with bytes of the same size
// and restores its modification time. Only a reader that opens it can tell.
func ScrambleRecord(tb testing.TB, path string) {
	tb.Helper()
	info, err := os.Stat(path)
	if err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), int(info.Size())), 0o600); err != nil {
		tb.Fatal(err)
	}
	if err := os.Chtimes(path, time.Time{}, info.ModTime()); err != nil {
		tb.Fatal(err)
	}
}

// FileDigests digests the regular files below the directories, by path,
// whose names keep accepts. A missing directory has no files.
func FileDigests(tb testing.TB, keep func(name string) bool, directories ...string) map[string][32]byte {
	tb.Helper()
	out := make(map[string][32]byte)
	for _, directory := range directories {
		err := filepath.WalkDir(directory, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() || !keep(d.Name()) {
				return err
			}
			data, err := os.ReadFile(path)
			out[path] = sha256.Sum256(data)
			return err
		})
		if err != nil && !os.IsNotExist(err) {
			tb.Fatal(err)
		}
	}
	return out
}

// WriteFooterUsageTree uses synthetic, deterministic logs and no inference.
func WriteFooterUsageTree(tb testing.TB, directory string) FooterUsageFixture {
	tb.Helper()
	if err := os.MkdirAll(directory, 0o700); err != nil {
		tb.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)
	day := func(d, hour, minute int) time.Time { return time.Date(2026, 12, d, hour, minute, 0, 0, time.UTC) }
	f := FooterUsageFixture{Root: "main", Children: map[string]session.ID{}, Parents: map[string]session.ID{}, Now: now}
	runtime := jsontext.Value(`{"Provider":{"provider":"claude","model":{"id":"opus"}},"ReasoningEffort":"max"}`)
	put := func(log *settledLog, at time.Time, kind sessionstore.ItemKind, data any) {
		log.at = at.Add(-time.Second)
		log.item(kind, data)
	}
	activity := func(log *settledLog, at time.Time, a llm.ActivityRecord) {
		put(log, at, sessionstore.ItemHostRecord, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity, Activity: &a})
	}
	previous := map[*settledLog]session.TurnID{}
	respond := func(log *settledLog, at time.Time, turn session.TurnID, provider, currency string, value float64) {
		put(log, at.Add(-time.Second), sessionstore.ItemTurn, session.Turn{ID: turn, PreviousTurnID: previous[log], Type: session.TurnRegular})
		previous[log] = turn
		u := llm.Usage{InputTokens: 100, OutputTokens: 10}
		if currency != "" {
			u.Charge = &llm.Charge{Currency: currency, BillingSource: "plan", Charged: new(value), List: new(value)}
		}
		put(log, at, sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: turn, Response: llm.Response{
			ID: string(turn), Provider: provider, Model: "fixture", Stop: llm.StopComplete, Usage: u}})
	}
	window := func(log *settledLog, at time.Time, name string, percent float64) {
		activity(log, at, llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", ID: "window", Model: "opus",
			Subscription: []llm.SubscriptionUsage{{Window: name, Status: "allowed", UsedPercent: new(percent), ResetsAt: at.Add(5 * time.Hour)}}})
	}
	// A Claude request that never gets its response stays pending.
	request := func(log *settledLog, at time.Time, turn string) {
		activity(log, at, llm.ActivityRecord{Kind: "claude_stream", ID: turn + "/stream/1", Provider: "claude", Model: "opus", StartedAt: at,
			Reason: `{"event":"message_start"}`, RequestUsage: &llm.RequestUsage{Input: new(int64(50)), Read: new(int64(5))}})
	}
	logs := map[session.ID]*settledLog{}
	type child struct {
		handle, parent, template, layer string
		status                          operation.Status
		budget                          int
		queued                          uint64
		start                           time.Time
	}
	// In start order: each log's records stay in time order, and a parent's
	// log exists when it starts its own children.
	children := []child{
		{"old", "", "worker-max", "", operation.StatusCompleted, 0, 0, day(5, 9, 0)},
		{"lead", "", "lead", "lead", operation.StatusCompleted, 6, 0, day(5, 11, 0)},
		{"worker", "lead", "worker-max", "worker", operation.StatusCompleted, 3, 1, day(5, 12, 0)},
		{"pending", "", "worker-max", "", operation.StatusFailed, 0, 1, day(5, 13, 0)},
		{"live", "", "worker-low", "", operation.StatusAwaiting, 0, 0, day(6, 11, 0)},
		{"today", "", "worker-max", "", operation.StatusCompleted, 4, 2, day(6, 23, 0)},
	}
	root := &settledLog{tb: tb, at: day(5, 8, 0)}
	root.header(f.Root, runtime)
	logs[f.Root] = root
	for _, c := range children {
		parent := f.Root
		if c.parent != "" {
			parent = f.Children[c.parent]
		}
		handle := operation.ID(c.handle)
		id := subagent.ChildID(parent, handle)
		f.Children[c.handle], f.Parents[c.handle] = id, parent
		log := &settledLog{tb: tb, at: c.start}
		log.header(id, subagent.ChildConfig{Version: 1, ParentID: parent, ChildID: id, OperationID: handle, Template: c.template, Layer: c.layer,
			SessionDirectory: directory, Workspace: directory, Runtime: runtime, ReadyID: inbox.ID("ready:" + c.handle), Task: c.handle + " task",
			Policy: permission.Config{Tools: []string{"Finish"}}})
		logs[id] = log

		// The parent's start: queue position, start activity, intent and
		// the RemoteJob's latest status.
		p := logs[parent]
		if c.queued > 0 {
			activity(p, c.start.Add(-time.Minute), llm.ActivityRecord{Kind: "child_queued", ID: c.handle, QueueOrder: c.queued})
		}
		activity(p, c.start, llm.ActivityRecord{Kind: "child_start", ID: c.handle, Template: c.template, Provider: "claude", Model: "opus",
			Effort: "max", StartedAt: c.start, Layer: subagent.RoleGroup(c.template)})
		plan := subagent.Plan{Version: 1, Action: "start", ParentID: parent, Template: c.template, Text: c.handle + " task\nprivate-task-body",
			Configuration: &subagent.Template{Workspace: directory, Runtime: runtime, Layer: c.layer, Policy: permission.Config{Tools: []string{"Finish"}}},
			Brief:         subagent.BriefFields{BudgetSteps: c.budget}, Notify: true}
		spec, err := subagent.NewSpec(plan)
		if err != nil {
			tb.Fatal(err)
		}
		encoded, _ := json.Marshal(spec)
		payload, _ := json.Marshal(inbox.ControlMessage{Mode: inbox.DispatchOperation, Parameters: inbox.OperationIntent{OperationID: c.handle, ToolName: "SubagentStart", Spec: encoded}})
		put(p, c.start, sessionstore.ItemInput, inbox.Input{ID: inbox.ID(c.handle), Kind: inbox.InputControl, Payload: payload})
		state, err := operation.DecodeRemoteJobState(operation.Operation{Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength})
		if err != nil {
			tb.Fatal(err)
		}
		state.Handle, _ = json.Marshal(subagent.Handle{Version: 1, ParentID: parent, ChildID: id, OperationID: handle})
		data, _ := json.Marshal(state)
		p.line("operation", struct{ Operation operation.Operation }{operation.Operation{ID: handle, ToolName: "SubagentStart", Type: spec.Type,
			Version: spec.Version, State: data, Status: c.status, MaxOutputLength: spec.MaxOutputLength}})
	}

	// Spend and subscription evidence, in each log's time order.
	old := logs[f.Children["old"]]
	request(old, day(5, 9, 10), "waiting") // the first observation of old
	respond(old, day(5, 10, 0), "usd", "metered", "USD", 1.25)
	window(old, day(5, 10, 30), "five_hour", 30)
	respond(old, day(5, 10, 40), "claude", "claude", "", 0)
	respond(old, day(5, 11, 0), "eur", "metered", "EUR", 0.5)
	window(old, day(5, 11, 30), "seven_day", 12)

	lead := logs[f.Children["lead"]]
	respond(lead, day(5, 12, 10), "usd", "metered", "USD", 2)
	window(lead, day(5, 12, 20), "five_hour", 20)

	worker := logs[f.Children["worker"]]
	respond(worker, day(5, 12, 30), "gbp", "other", "GBP", 3)
	window(worker, day(5, 12, 40), "seven_day_opus", 10)
	request(worker, day(5, 12, 50), "late")

	pending := logs[f.Children["pending"]]
	respond(pending, day(5, 13, 30), "jpy", "metered", "JPY", 150)
	window(pending, day(5, 13, 40), "five_hour", 35)

	live := logs[f.Children["live"]]
	respond(live, day(6, 12, 0), "usd", "metered", "USD", 0.75)
	window(live, day(6, 12, 30), "five_hour", 45)

	today := logs[f.Children["today"]]
	respond(today, day(6, 23, 30), "usd-yesterday", "metered", "USD", 4)
	window(today, day(6, 23, 40), "seven_day", 55)
	respond(today, day(7, 2, 0), "usd-today", "metered", "USD", 0.25)
	respond(today, day(7, 2, 10), "unpriced", "metered", "", 0)

	respond(root, day(7, 1, 0), "root", "metered", "USD", 0.5)
	for id, log := range logs {
		log.write(directory, id)
	}
	return f
}

// AppendItem appends the next canonical item to the record at path, as a
// writer that is not the Session's owner would. The record must end with an
// item.
func AppendItem(tb testing.TB, path string, at time.Time, kind sessionstore.ItemKind, data any) {
	tb.Helper()
	record, err := os.ReadFile(path)
	if err != nil {
		tb.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSuffix(record, []byte("\n")), []byte("\n"))
	var last struct {
		Data struct{ Item sessionstore.Item } `json:"data"`
	}
	if err := json.Unmarshal(lines[len(lines)-1], &last); err != nil || last.Data.Item.Sequence == 0 {
		tb.Fatalf("last record of %s: %v", path, err)
	}
	log := &settledLog{tb: tb, seq: last.Data.Item.Sequence, at: at.Add(-time.Second)}
	log.item(kind, data)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		tb.Fatal(err)
	}
	_, err = f.Write(log.out.Bytes())
	if err = errors.Join(err, f.Close()); err != nil {
		tb.Fatal(err)
	}
}
