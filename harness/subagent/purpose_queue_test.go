package subagent

import (
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

func TestRoleAdmissionAcrossLeads(t *testing.T) {
	limits := admissionLimits{"work", 8, 2}
	entries := []usageEntry{}
	for _, id := range []session.ID{"a", "b", "c", "d"} {
		n := &usageNode{started: map[operation.ID]bool{}, queued: map[operation.ID]uint64{}, children: usageChildStarts{starts: map[operation.ID]usageStart{}}}
		for _, h := range []operation.ID{"1", "2"} {
			n.children.starts[h] = usageStart{limits: limits, Handle: h, Status: operation.StatusAwaiting}
			n.started[h] = true
		}
		entries = append(entries, usageEntry{SessionUsage: SessionUsage{ID: id}, node: n})
	}
	a := entries[0].node
	a.children.starts["3"] = usageStart{limits: limits, Handle: "3", Status: operation.StatusAwaiting}
	a.queued["3"] = 42
	if p := admissionPosition(entries, "b", "4", limits); !p.blocked || p.active != 8 || p.last != 42 {
		t.Fatal(p)
	}
	if p := admissionPosition(entries, "a", "review", admissionLimits{"review", 1, 0}); p.blocked || p.ahead != 0 {
		t.Fatal("blocked work held review", p)
	}
	b := entries[1].node
	done := b.children.starts["2"]
	done.Status = operation.StatusCompleted
	b.children.starts["2"] = done
	if p := admissionPosition(entries, "a", "3", limits); !p.blocked || p.active != 7 {
		t.Fatal("per-lead limit", p)
	}
	if p := admissionPosition(entries, "b", "4", limits); p.blocked || p.ahead != 0 {
		t.Fatal("other lead not admitted", p)
	}
	a.children.starts["2"] = done
	if p := admissionPosition(entries, "b", "4", limits); p.blocked || p.ahead != 1 {
		t.Fatal("lost original FIFO when eligible", p)
	}
	if p := admissionPosition(entries, "a", "3", limits); p.blocked || p.ahead != 0 || p.order != 42 {
		t.Fatal(p)
	}
}

func TestPurposeLimitsSurviveSpendSummary(t *testing.T) {
	want := admissionLimits{"team-worker", 8, 2}
	n := usageNode{children: usageChildStarts{starts: map[operation.ID]usageStart{"first": {Handle: "first", limits: want}}}}
	data, err := encodeSpendSummary(n.spendSummary("root", localfile.ArchivedAnalysisEnd{}))
	if err != nil {
		t.Fatal(err)
	}
	restored, err := decodeSpendSummary(data, "root")
	if err != nil {
		t.Fatal(err)
	}
	if got := restored.node(localfile.UsageCursor{}).children.starts["first"].limits; got != want {
		t.Fatal(got)
	}
}
