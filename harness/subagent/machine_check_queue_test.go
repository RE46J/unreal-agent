package subagent_test

import (
	"context"
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	sub "github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/subagent/machinecheck"
)

// awaitTerminalChild waits for one named start to reach a terminal status.
func awaitTerminalChild(t *testing.T, s *host.Session, id operation.ID) operation.Operation {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for {
		view, err := s.Inspect(0, 256)
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range view.Operations {
			if op.ID == id && (op.Status == operation.StatusCompleted || op.Status == operation.StatusFailed || op.Status == operation.StatusCanceled) {
				return op
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("child %s did not end: %+v", id, view.Operations)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// queueParent keeps the session store outside the work root, so only the
// children's own changes show in git.
func queueParent(t *testing.T, work, store string, cap int, model adapter) (*host.Host, *host.Session, map[string]sub.Template) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	worker := sub.Template{Workspace: work, Runtime: jsontext.Value(`{"provider":"fake","profile":"v1"}`),
		Policy: permission.Config{Tools: []string{"Finish", "SendParent"}, ProcessMode: permission.ProcessUnrestricted, FilesystemUnrestricted: true, NetworkUnrestricted: true}}
	templates := map[string]sub.Template{"default": worker}
	c := sub.Config{Directory: store, Binary: exe, Arguments: []string{"-test.run=^TestChildServerHelper$"}, Environment: append(os.Environ(), "UNREAL_SUBAGENT_HELPER=1"),
		Templates: templates, MaxActiveChildren: cap}
	h, err := host.New(t.Context(), host.Config{Directory: store, Build: factory(c, model)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	s, err := h.Open(t.Context(), host.Options{Mode: host.Create, ID: "root", Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatal(err)
	}
	return h, s, templates
}

// A child that waited in the queue records the work root as it was when the
// queue admitted it, so what another child changed during the wait is not
// counted as this child's change.
func TestChildStartRecordsTheWorkRootAfterTheQueueAdmits(t *testing.T) {
	work := t.TempDir()
	gitWork(t, work, "init", "-q")
	if err := os.WriteFile(filepath.Join(work, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitWork(t, work, "add", "base.txt")
	gitWork(t, work, "commit", "-q", "-m", "base")

	idle := adapter(func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
		return llm.Response{Stop: llm.StopComplete}, nil
	})
	_, parent, templates := queueParent(t, work, t.TempDir(), 1, idle)

	holder := startLedgerChild(t, parent, templates, "holder", "default", "wait", 0)
	if !ledgerHandle(t, parent, holder).Started {
		t.Fatal("holder did not take the only slot")
	}
	queued := sub.StartOperationID(parent.ID, "queued")
	if _, err := sub.StartChildWithBrief(t.Context(), parent, parent.Generation, "queued", "default", "finish",
		sub.BriefFields{Title: "queued", MachineCheck: sub.MachineCheck{Command: "true", Paths: "base.txt"}}, templates, nil, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if handle := ledgerHandle(t, parent, queued); handle.QueuedAhead != nil && !handle.Started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the child was not queued behind the holder")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Another child changes the work root while this one waits.
	if err := os.WriteFile(filepath.Join(work, "during-wait.txt"), []byte("other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cancelLedgerChild(t, parent, holder)

	op := awaitTerminalChild(t, parent, queued)
	if op.Status != operation.StatusCompleted {
		t.Fatalf("queued child = %+v", op)
	}
	handle, err := sub.DecodeHandle(op)
	if err != nil {
		t.Fatal(err)
	}
	start := handle.CheckStart
	if start == nil || start.Error != "" {
		t.Fatalf("check start = %+v", start)
	}
	if _, ok := start.Files["during-wait.txt"]; !ok {
		t.Fatalf("check start was recorded before the queue admitted the child: %+v", start.Files)
	}
	result := machinecheck.Verify(t.Context(), work, *start, machinecheck.Check{Command: "true", Globs: []string{"base.txt"}})
	if !result.Passed || slices.Contains(result.Changed, "during-wait.txt") {
		t.Fatalf("the wait counted as this child's change: %+v", result)
	}
}
