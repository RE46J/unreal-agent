package subagent_test

import (
	"context"
	"os"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	sub "github.com/unreallabsai/unreal-agent/harness/subagent"
)

// Use real child processes and the persisted queue, with the same worker
// template for both purposes. A blocked implementation slot must not stall
// an independent review, even when the tree has no overall limit.
func TestPurposeQueueAdmitsEligibleReviewBeforeBlockedWorker(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                   string
		tree, total, perParent int
	}{
		{"purpose-in-limited-tree", 2, 1, 0},
		{"parent-in-unlimited-tree", 0, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			templates := map[string]sub.Template{"worker": {
				Workspace: dir, Runtime: []byte(`{"Provider":{"provider":"fake","model":{"id":"test-model"}},"ReasoningEffort":"high"}`),
				Policy: permission.Config{Tools: []string{"Finish", "SendParent"}},
			}}
			cfg := sub.Config{
				Directory: dir, Binary: exe, Arguments: []string{"-test.run=^TestChildServerHelper$"},
				Environment: append(os.Environ(), "UNREAL_SUBAGENT_HELPER=1"),
				Templates:   templates, MaxActiveChildren: tc.tree,
				ValidateTemplate: func(_, chosen sub.Template) error { return nil },
			}
			idle := adapter(func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
				return llm.Response{Stop: llm.StopComplete}, nil
			})
			h, err := host.New(t.Context(), host.Config{Directory: dir, Build: factory(cfg, idle)})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			parent, err := h.Create(t.Context(), host.Options{ID: "parent", Policy: permission.Unrestricted()})
			if err != nil {
				t.Fatal(err)
			}
			roles := func(context.Context, session.ID) ([]sub.Purpose, error) {
				return []sub.Purpose{
					{ID: "implement", Role: "worker", MaxActive: tc.total, MaxPerParent: tc.perParent},
					{ID: "review", Role: "worker", MaxActive: 1},
				}, nil
			}
			resolve := func(_ context.Context, _ *host.Session, _ string, tmpl sub.Template, _ *sub.RuntimeRequest) (sub.Template, error) {
				return tmpl, nil
			}
			start := func(id inbox.ID, purpose, task string) operation.ID {
				t.Helper()
				opt := sub.StartOptions{PurposeID: purpose, Purposes: roles}
				if _, err := sub.StartChildWithOptions(t.Context(), parent, parent.Generation, id, "*", task, sub.BriefFields{}, templates, nil, resolve, opt, true); err != nil {
					t.Fatal(err)
				}
				return sub.StartOperationID(parent.ID, id)
			}
			first := start("first", "implement", "wait")
			if !ledgerHandle(t, parent, first).Started {
				t.Fatal("initial worker did not start")
			}
			second := start("second", "implement", "finish")
			stillQueued := func() {
				t.Helper()
				if handle := ledgerHandle(t, parent, second); handle.Started || handle.QueuedAhead == nil {
					t.Fatalf("worker should be waiting for its own purpose slot: %+v", handle)
				}
			}
			stillQueued()
			reviewer := start("review", "review", "finish")
			if op := awaitTerminalChild(t, parent, reviewer); op.Status != operation.StatusCompleted {
				t.Fatalf("review failed: %v", op.Status)
			}
			stillQueued()
			cancelLedgerChild(t, parent, first)
			if op := awaitTerminalChild(t, parent, first); op.Status != operation.StatusCanceled {
				t.Fatalf("holder status: %v", op.Status)
			}
			if op := awaitTerminalChild(t, parent, second); op.Status != operation.StatusCompleted {
				t.Fatalf("worker not released: %v", op.Status)
			}
		})
	}
}
