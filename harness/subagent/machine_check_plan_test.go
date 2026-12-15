package subagent_test

import (
	"context"
	"errors"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	sub "github.com/unreallabsai/unreal-agent/harness/subagent"
)

func TestPlanAndStartRejectMalformedMachineCheck(t *testing.T) {
	for _, check := range []sub.MachineCheck{
		{Command: " ", Paths: "a.go"},
		{Command: "make check"},
		{Command: "make check", Paths: "/abs"},
		{Command: "make check", Paths: "a/../../b"},
		{Command: "make check", Paths: "a/["},
	} {
		plan := sub.Plan{Version: 1, Action: "start", ParentID: "parent", Template: "worker", Text: "task", Configuration: &sub.Template{Workspace: t.TempDir(), Runtime: []byte(`{}`)}, Brief: sub.BriefFields{MachineCheck: check}}
		if err := plan.Validate(); err == nil {
			t.Fatalf("plan accepted machine check %+v", check)
		}
		if _, err := sub.NewSpec(plan); err == nil {
			t.Fatalf("spec accepted machine check %+v", check)
		}
	}
	valid := sub.Plan{Version: 1, Action: "start", ParentID: "parent", Template: "worker", Text: "task", Configuration: &sub.Template{Workspace: t.TempDir(), Runtime: []byte(`{}`)}, Brief: sub.BriefFields{MachineCheck: sub.MachineCheck{Command: "make check", Paths: "a.go, b/**"}}}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestStartChildWithBriefRejectsMalformedMachineCheck(t *testing.T) {
	dir := t.TempDir()
	templates := map[string]sub.Template{"worker": {Workspace: dir, Runtime: []byte(`{"provider":"fake","profile":"v1"}`), Policy: permission.Config{Tools: []string{"Finish"}}}}
	h, err := host.New(t.Context(), host.Config{Directory: dir, Build: factory(sub.Config{Directory: dir}, adapter(func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
		return llm.Response{}, nil
	}))})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	parent, err := h.Create(t.Context(), host.Options{ID: "parent", Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatal(err)
	}
	brief := sub.BriefFields{MachineCheck: sub.MachineCheck{Command: "make check", Paths: "/abs"}}
	_, err = sub.StartChildWithBrief(t.Context(), parent, parent.Generation, "start-input", "worker", "task", brief, templates, nil, nil)
	var runtimeErr *sub.RuntimeError
	if err == nil || !errors.As(err, &runtimeErr) || runtimeErr.Code != "invalid_machine_check" {
		t.Fatalf("start error = %v", err)
	}
	if _, ok := parent.OperationIntent("start-input"); ok {
		t.Fatal("a rejected start left an intent")
	}
}
