package subagent_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	sub "github.com/unreallabsai/unreal-agent/harness/subagent"
)

func TestPurposeQueuedStartKeepsAcceptedSelectionAndWork(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base := sub.Template{Workspace: dir, Runtime: []byte(`{"Provider":{"provider":"fake","model":{"id":"test-model"}},"ReasoningEffort":"high"}`), Policy: permission.Config{Tools: []string{"Finish", "SendParent"}}}
	templates := map[string]sub.Template{"worker": base}
	cfg := sub.Config{Directory: dir, Binary: exe, Arguments: []string{"-test.run=^TestChildServerHelper$"}, Environment: append(os.Environ(), "UNREAL_SUBAGENT_HELPER=1"), Templates: templates, MaxActiveChildren: 1,
		ValidateTemplate: func(_, chosen sub.Template) error {
			if chosen.PurposeID != "review" || chosen.PurposeRevision != 4 || chosen.PurposeChoice == nil || chosen.PurposeChoice.Model != "test-model" {
				return errors.New("expected recorded selection")
			}
			return nil
		}}
	h, err := host.New(t.Context(), host.Config{Directory: dir, Build: factory(cfg, adapter(func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
		return llm.Response{Stop: llm.StopComplete}, nil
	}))})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	parent, err := h.Create(t.Context(), host.Options{ID: "parent", Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatal(err)
	}
	holder := startLedgerChild(t, parent, templates, "holder", "worker", "wait", 0)
	if !ledgerHandle(t, parent, holder).Started {
		t.Fatal("missing holder")
	}
	reads := 0
	options := sub.StartOptions{WorkID: "W1", PurposeID: "review", Purposes: func(context.Context, session.ID) ([]sub.Purpose, error) {
		reads++
		if reads != 1 {
			return nil, errors.New("purpose changed after admission")
		}
		return []sub.Purpose{{ID: "review", Role: "worker", Revision: 4, First: &sub.PurposeCandidate{Provider: "fake", Model: "test-model"}, Next: &sub.PurposeCandidate{Provider: "backup", Model: "not-selected"}}}, nil
	}}
	resolve := func(_ context.Context, _ *host.Session, _ string, tmpl sub.Template, _ *sub.RuntimeRequest) (sub.Template, error) {
		return tmpl, nil
	}
	start := func(opt sub.StartOptions) error {
		_, err := sub.StartChildWithOptions(t.Context(), parent, parent.Generation, "attempt", "*", "finish", sub.BriefFields{Purpose: "not routing"}, templates, nil, resolve, opt, true)
		return err
	}
	if err := start(options); err != nil {
		t.Fatal(err)
	}
	id := sub.StartOperationID(parent.ID, "attempt")
	if state := ledgerHandle(t, parent, id); state.QueuedAhead == nil || state.Started {
		t.Fatalf("expected queued %#v", state)
	}
	if err := start(options); err != nil {
		t.Fatal("retry consulted current settings", err)
	}
	for _, altered := range []sub.StartOptions{{WorkID: "W2", PurposeID: "review"}, {WorkID: "W1", PurposeID: "changed"}} {
		if err := start(altered); !errors.Is(err, host.ErrConflict) {
			t.Fatalf("mismatched retry accepted %v", err)
		}
	}
	cancelLedgerChild(t, parent, holder)
	op := awaitTerminalChild(t, parent, id)
	if op.Status != operation.StatusCompleted || reads != 1 {
		t.Fatalf("queued launch %v reads %d", op.Status, reads)
	}
	plan, err := sub.DecodePlan(op)
	if err != nil || plan.WorkID != "W1" || plan.Brief.Purpose != "not routing" || strings.Contains(string(op.State), "not-selected") {
		t.Fatalf("unexpected start: %+v %v", plan, err)
	}
	next, err := sub.ContinuationPlan(parent, id, "recheck")
	if err != nil || next.WorkID != "W1" {
		t.Fatal(next, err)
	}
	view, err := sub.ReadChildSnapshot(t.Context(), dir, plan.ChildID)
	if err != nil || view.Configuration == nil || view.Configuration.PurposeID != "review" || view.Configuration.PurposeRevision != 4 {
		t.Fatalf("child configuration lost purpose %v %v", view.Configuration, err)
	}
}

func TestPurposeNeverConfersNewDelegationCapabilities(t *testing.T) {
	options := sub.StartOptions{PurposeID: "team", Purposes: func(context.Context, session.ID) ([]sub.Purpose, error) {
		return []sub.Purpose{{ID: "team", Role: "lead"}, {ID: "review", Role: "worker"}}, nil
	}}
	templates := map[string]sub.Template{"worker-low": {}}
	for _, name := range []string{"", "*", "lead", "worker-low"} {
		if _, _, err := options.ResolveStart(t.Context(), "parent", templates, name); err == nil {
			t.Fatal("unauthorized lead launch", name)
		}
	}
	if _, _, err := options.ResolveStart(t.Context(), "worker", nil, "*"); err == nil {
		t.Fatal("worker gained children")
	}
}
