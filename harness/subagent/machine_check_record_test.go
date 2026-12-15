package subagent

import (
	"context"
	"encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent/machinecheck"
)

func checkGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func checkWrite(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fullAccessContext carries a controller in Full Access over an unrestricted
// ceiling, as a parent running without approval has.
func fullAccessContext(t *testing.T) (context.Context, func()) {
	t.Helper()
	control := permission.NewController(context.Background(), permission.Unrestricted(), permission.Unrestricted(), 0)
	ctx := permission.WithController(permission.WithPolicy(context.Background(), permission.Unrestricted()), control)
	key, release := control.AcquireControl()
	if err := control.SetMode(key, control.Snapshot().Revision, permission.FullAccess); err != nil {
		t.Fatal(err)
	}
	return ctx, func() { release(); control.Close() }
}

// A pass the owner cannot record is not a pass: the check is kept as failed
// with the reason, so the parent is woken to decide for itself.
func TestMachineCheckPassWithoutARecordableAcceptanceIsNotAPass(t *testing.T) {
	dir := t.TempDir()
	checkGit(t, dir, "init", "-q")
	checkWrite(t, dir, "a.txt", "one\n")
	checkGit(t, dir, "add", "a.txt")
	checkGit(t, dir, "commit", "-q", "-m", "base")
	start := machinecheck.Snapshot(t.Context(), dir)
	if start.Error != "" {
		t.Fatalf("snapshot: %s", start.Error)
	}
	checkWrite(t, dir, "a.txt", "two\n")

	// A Session that never ran cannot append a canonical record.
	owner := &host.Session{ID: "parent"}
	m, err := NewManager(t.Context(), Config{Owner: owner})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	j := &job{operation: operation.Operation{ID: "child-start-one"}}
	p := Plan{Version: 1, Action: "start", ParentID: "parent", Template: "worker", Text: "task", Configuration: &Template{Workspace: dir, Runtime: []byte(`{}`)},
		Brief: BriefFields{MachineCheck: MachineCheck{Command: "true", Paths: "a.txt"}}}
	state := &operation.RemoteJobState{}
	handle := Handle{Version: 1, ParentID: "parent", ChildID: ChildID("parent", "child-start-one"), OperationID: "child-start-one",
		Finish: &sessionstore.FinishRecord{Result: sessionstore.FinishResult{Status: "completed", Summary: "done"}}, CheckStart: &start}
	state.Handle, _ = json.Marshal(handle)

	ctx, closeControls := fullAccessContext(t)
	defer closeControls()
	m.checkFinishedChild(ctx, j, p, state)

	var got Handle
	if err := json.Unmarshal(state.Handle, &got); err != nil {
		t.Fatal(err)
	}
	if got.Check == nil || got.Check.Passed || len(got.Check.Reasons) != 1 || !strings.HasPrefix(got.Check.Reasons[0], "the harness could not record the acceptance: ") {
		t.Fatalf("check = %+v", got.Check)
	}
	if len(got.Check.Changed) != 1 || got.Check.Changed[0] != "a.txt" || got.Check.Exit != 0 {
		t.Fatalf("the check itself did not run: %+v", got.Check)
	}
}

// A child stopped while its check runs is not accepted: the cancel reaches the
// run as it did before, and the check leaves no acceptance behind.
func TestMachineCheckStoppedMidRunLeavesNoAcceptance(t *testing.T) {
	dir := t.TempDir()
	checkGit(t, dir, "init", "-q")
	checkWrite(t, dir, "a.txt", "one\n")
	checkGit(t, dir, "add", "a.txt")
	checkGit(t, dir, "commit", "-q", "-m", "base")
	start := machinecheck.Snapshot(t.Context(), dir)
	checkWrite(t, dir, "a.txt", "two\n")

	owner := &host.Session{ID: "parent"}
	m, err := NewManager(t.Context(), Config{Owner: owner})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	cancel := make(chan struct{})
	close(cancel)
	j := &job{operation: operation.Operation{ID: "child-start-one"}, cancel: cancel}
	p := Plan{Version: 1, Action: "start", ParentID: "parent", Template: "worker", Text: "task", Configuration: &Template{Workspace: dir, Runtime: []byte(`{}`)},
		Brief: BriefFields{MachineCheck: MachineCheck{Command: "true", Paths: "a.txt"}}}
	state := &operation.RemoteJobState{}
	handle := Handle{Version: 1, ParentID: "parent", ChildID: ChildID("parent", "child-start-one"), OperationID: "child-start-one",
		Finish: &sessionstore.FinishRecord{Result: sessionstore.FinishResult{Status: "completed", Summary: "done"}}, CheckStart: &start}
	state.Handle, _ = json.Marshal(handle)

	ctx, closeControls := fullAccessContext(t)
	defer closeControls()
	m.checkFinishedChild(ctx, j, p, state)

	var got Handle
	if err := json.Unmarshal(state.Handle, &got); err != nil {
		t.Fatal(err)
	}
	if got.Check != nil {
		t.Fatalf("a canceled child kept a check: %+v", got.Check)
	}
}
