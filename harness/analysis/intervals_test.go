package analysis

import (
	"bytes"
	"encoding/csv"
	"encoding/json/v2"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func intervalItems(node *TreeNode) func(any) {
	return func(v any) {
		// Two events can have identical timestamps, including the switch itself.
		node.Apply(sessionstore.Item{Sequence: node.after + 1, RecordedAt: time.Unix(1800000000, 0).UTC(), Data: v})
	}
}
func intervalConfig() sessionstore.HostRecord {
	return sessionstore.HostRecord{Kind: "configuration", Configuration: []byte(`{"Provider":{"provider":"openai-codex","model":{"id":"gpt-a"}},"ReasoningEffort":"high","PurposeID":"private-purpose","PurposeRevision":7}`)}
}
func intervalSelect(kind, provider, model string, revision uint64, fast bool) sessionstore.HostRecord {
	return sessionstore.HostRecord{Kind: kind, Selection: &sessionstore.RuntimeSelection{Version: 1, Revision: revision, Provider: provider, Model: model, Name: "private-name", RequestID: "private-request", Binding: `{"secret":"private-binding"}`, Effort: "high", Fast: fast}}
}
func intervalReply(id session.TurnID, input int64) sessionstore.ModelResponse {
	return sessionstore.ModelResponse{TurnID: id, Response: llm.Response{Usage: llm.Usage{InputTokens: input, OutputTokens: 2}}}
}
func TestOrchestrationAppliedNotQueuedAndReconciledTree(t *testing.T) {
	main := NewTreeNode("main-private", true)
	add := intervalItems(main)
	add(intervalConfig())
	add(session.Turn{ID: "a"})
	add(intervalSelect(sessionstore.HostRuntimeSelection, "openai-codex", "gpt-canceled", 1, false))
	add(intervalSelect(sessionstore.HostRuntimeSelection, "claude-code", "claude-b", 2, false))
	if len(main.metrics().roles.Periods) != 1 {
		t.Fatal("pending choice changed the current main")
	}
	add(intervalSelect(sessionstore.HostRuntimeApplied, "claude-code", "claude-b", 2, false))
	// An out-of-order old response keeps the original turn's effective runtime.
	add(intervalReply("a", 100))
	add(session.Turn{ID: "b", RuntimeRevision: 2})
	add(intervalReply("b", 150))
	// A terminal CLI total must replace the interim response, not double it.
	add(sessionstore.HostRecord{Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{Kind: "claude_usage", ID: "b", Model: "claude-b", Provider: "claude-code", Usage: &llm.Usage{InputTokens: 150, OutputTokens: 3}}})
	add(sessionstore.HostRecord{Kind: sessionstore.HostChildReview, ChildReview: &sessionstore.ChildReview{Handle: "private-op", ChildID: "private-child", Decision: "reject", Reason: "private-reason"}})
	add(intervalSelect(sessionstore.HostRuntimeApplied, "openai-codex", "gpt-a", 3, false))
	add(intervalSelect(sessionstore.HostRuntimeApplied, "openai-codex", "gpt-a", 4, false))
	add(session.Turn{ID: "a2", RuntimeRevision: 4})
	reply := intervalReply("a2", 50)
	reply.Response.Model = "gpt-observed"
	reply.Response.Provider = "openai-codex"
	add(reply)
	main.Observe(NodeObservation{Observed: true})
	nodes := []*TreeNode{main}
	for i, input := range []int64{400, 200} {
		child := NewTreeNode(session.ID([]string{"private-child", "private-grandchild"}[i]), false)
		obs := intervalItems(child)
		obs(intervalConfig())
		obs(session.Turn{ID: "x"})
		obs(intervalReply("x", input))
		child.Observe(NodeObservation{Parent: nodes[i].sessionID(), Observed: true})
		nodes = append(nodes, child)
	}
	tree := ProjectedTree(nodes, time.Now().UTC(), false)
	r := tree.Report(time.Now().UTC(), nil)
	a := r.Tree.Orchestration
	if a.Total.Input != 900 || a.Delegated.Input != 600 || a.Total.Output != 11 || len(a.Actors) != 3 {
		t.Fatalf("double count or lost usage: %+v", a)
	}
	periods := a.Actors[0].Periods
	if len(periods) != 3 || periods[0].ID == periods[2].ID || periods[0].Usage.Input != 100 || periods[1].Usage.Input != 150 || periods[2].Usage.Input != 50 || periods[2].DifferentModel != 1 || periods[2].Closed {
		t.Fatalf("incorrect boundaries %+v", periods)
	}
	if m := a.GroupMain(); len(m) != 2 || m[0].Usage.Input != 150 || m[1].Samples != 1 {
		t.Fatalf("groups: %+v", m)
	}
	if n := a.Actors[0]; n.Records[0].Kind != "claude_usage" || n.Records[1].Model != "gpt-a" || n.Records[2].Model != "gpt-observed" || n.PurposeRevision != 7 {
		t.Fatalf("records %+v", n)
	}
	if w := r.Tree.Work; w == nil || len(w.Judgments) != 1 || w.Judgments[0].Interval != periods[1].ID || w.Judgments[0].Child != a.Actors[1].ID {
		t.Fatal("wrong evaluator or actor", w)
	}
	if !reflect.DeepEqual(tree.Snapshot(nil).Orchestration, a) {
		t.Fatal("replay changed observations")
	}
	checkIntervalExports(t, r)
}

func checkIntervalExports(t *testing.T, r Report) {
	t.Helper()
	wire, err := json.Marshal(TreeData{Report: r}.Export())
	if err != nil {
		t.Fatal(err)
	}
	var round TreeData
	if err = json.Unmarshal(wire, &round); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"Research JSON", "CSV"} {
		raw, err := Encode(round.Report, format)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte("private")) || bytes.Contains(raw, []byte("main-private")) || bytes.Contains(raw, []byte("Dashboard")) {
			t.Fatalf("unexpected private information in %s", format)
		}
		if !bytes.Contains(raw, []byte("gpt-observed")) || !bytes.Contains(raw, []byte("reject")) {
			t.Fatalf("missing actual model or judgment in %s", format)
		}
		if format == "CSV" {
			rows, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
			if err != nil {
				t.Fatal(err)
			}
			var total int
			for _, row := range rows[1:] {
				if row[0] == "execution" {
					n, e := strconv.Atoi(row[11])
					if e != nil {
						t.Fatal(e)
					}
					total += n
				} else if row[11] != "" {
					t.Fatal("duplicated subtotal", row)
				}
			}
			if total != 900 {
				t.Fatalf("csv input total %d", total)
			}
			file, err := Export(t.Context(), t.TempDir()+"/out", format, r)
			if err != nil || !strings.HasSuffix(file, ".csv") {
				t.Fatalf("CSV export: %q %v", file, err)
			}
			if data, e := os.ReadFile(file); e != nil || !bytes.Equal(raw, data) {
				t.Fatal("saved report differs", e)
			}
		}
	}
}

func TestOrchestrationForkMissingAndSpeedSwitch(t *testing.T) {
	node := NewTreeNode("private-name", true)
	add := intervalItems(node)
	add(intervalConfig())
	add(session.Turn{ID: "old"})
	add(intervalReply("old", 11))
	add(sessionstore.Fork{ParentID: "parent", PreviousTurnID: "old"})
	if node.intervalAt(4) != "" {
		t.Fatal("fork inherited an active period")
	}
	add(intervalConfig())
	add(session.Turn{ID: "new"})
	add(intervalReply("new", 5))
	add(intervalSelect(sessionstore.HostRuntimeApplied, "openai-codex", "gpt-a", 1, true))
	add(session.Turn{ID: "fast", RuntimeRevision: 1})
	add(intervalReply("fast", 9))
	add(session.Turn{ID: "unknown", RuntimeRevision: 17})
	add(intervalReply("unknown", 12))
	add(intervalSelect(sessionstore.HostRuntimeApplied, "https://private-user/path", "=private-formula", 2, false))
	node.Observe(NodeObservation{Observed: true})
	r := ProjectedTree([]*TreeNode{node}, time.Now(), false).Report(time.Now(), nil)
	a := r.Tree.Orchestration.Actors[0]
	if len(a.Periods) != 4 || !a.Periods[0].Inherited || a.Inherited.Input != 11 || a.Usage.Input != 26 || a.Unassigned.Input != 12 || a.Periods[2].Usage.Input != 9 || !a.Periods[2].Fast || a.Periods[3].Samples != 0 {
		t.Fatalf("fork or missing assignment %+v", a)
	}
	if len(r.Tree.Orchestration.GroupMain()) != 3 {
		t.Fatal("grouped inherited samples")
	}
	for _, format := range []string{"CSV", "Research JSON"} {
		raw, err := Encode(r, format)
		if err != nil || bytes.Contains(raw, []byte("private")) {
			t.Fatalf("private route or identity left in %s: %v", format, err)
		}
	}
}

func TestOrchestrationArchiveMatchesReplayedUsage(t *testing.T) {
	fixture := newSummaryTree(t)
	original, _ := fixture.fresh(t)
	fixture.archive(t, true)
	fixture.fresh(t)
	restored, _ := fixture.fresh(t)
	for _, format := range []string{"CSV", "Research JSON"} {
		before, err := Encode(original.Report, format)
		if err != nil {
			t.Fatal(err)
		}
		after, err := Encode(restored.Report, format)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("%s prior and archived projections differ (%d / %d bytes): %v", format, len(before), len(after), err)
		}
	}
}
