package subagent_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	sub "github.com/unreallabsai/unreal-agent/harness/subagent"
)

// checkParent is a parent whose model only reads, started with one child that
// carries brief. The store sits outside the work root, so the only changes the
// check sees are the child's own. The start uses the subagent command's path,
// which tells the parent when the child ends.
func checkParent(t *testing.T, work, store string, mode permission.Mode, task string, brief sub.BriefFields) (*host.Host, *host.Session, map[string]sub.Template) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	templates := map[string]sub.Template{"default": {Workspace: work, Runtime: jsontext.Value(`{"provider":"fake","profile":"v1"}`),
		Policy: permission.Config{Tools: []string{"Finish", "SendParent"}, ProcessMode: permission.ProcessUnrestricted, FilesystemUnrestricted: true, NetworkUnrestricted: true}}}
	model := adapter(func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
		return llm.Response{}, nil
	})
	config := sub.Config{Directory: store, Binary: binary, Arguments: []string{"-test.run=^TestChildServerHelper$"}, Environment: append(os.Environ(), "UNREAL_SUBAGENT_HELPER=1"), Templates: templates}
	h, err := host.New(t.Context(), host.Config{Directory: store, PermissionMaximum: permission.Unrestricted(), Build: factory(config, model)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	parent, err := h.Create(t.Context(), host.Options{ID: "parent", Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatal(err)
	}
	control, err := parent.PermissionControl(parent.Generation)
	if err != nil {
		t.Fatal(err)
	}
	key, release := control.AcquireControl()
	t.Cleanup(release)
	if err := control.SetMode(key, control.Snapshot().Revision, mode); err != nil {
		t.Fatal(err)
	}
	if _, err = sub.StartChildWithBrief(t.Context(), parent, parent.Generation, "task", "default", task, brief, templates, nil, nil); err != nil {
		t.Fatal(err)
	}
	return h, parent, templates
}

// endedNotice waits for the one ended notice of handle and returns it with how
// many arrived.
func endedNotice(t *testing.T, s *host.Session, handle operation.ID) (inbox.PeerMessage, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for {
		view, err := s.Inspect(0, 512)
		if err != nil {
			t.Fatal(err)
		}
		var found []inbox.PeerMessage
		for _, item := range view.History.Items {
			input, ok := item.Data.(inbox.Input)
			if !ok || input.Kind != inbox.InputPeer {
				continue
			}
			peer, err := input.DecodePeerMessage()
			if err == nil && peer.Kind == "ended" && peer.Handle == string(handle) {
				found = append(found, peer)
			}
		}
		if len(found) > 0 {
			return found[0], len(found)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no ended notice for %s: %s", handle, view.Failure)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// childReviews are the parent's canonical child reviews for handle.
func childReviews(t *testing.T, s *host.Session, handle operation.ID) []sessionstore.ChildReview {
	t.Helper()
	view, err := s.Inspect(0, 512)
	if err != nil {
		t.Fatal(err)
	}
	var reviews []sessionstore.ChildReview
	for _, item := range view.History.Items {
		if record, ok := item.Data.(sessionstore.HostRecord); ok && record.ChildReview != nil && record.ChildReview.Handle == string(handle) {
			reviews = append(reviews, *record.ChildReview)
		}
	}
	return reviews
}

func gitRepo(t *testing.T, dir string) {
	t.Helper()
	gitWork(t, dir, "init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitWork(t, dir, "add", "base.txt")
	gitWork(t, dir, "commit", "-q", "-m", "base")
}

func childHandle(t *testing.T, op operation.Operation) sub.Handle {
	t.Helper()
	handle, err := sub.DecodeHandle(op)
	if err != nil {
		t.Fatalf("%v: %+v", err, op)
	}
	return handle
}

// A child whose work stayed inside its paths and whose check command passed is
// accepted by the harness: the result is kept, one acceptance is recorded, and
// the parent receives one line instead of the report.
func TestFinishedChildPassingTheMachineCheckIsAcceptedByTheHarness(t *testing.T) {
	work, store := t.TempDir(), t.TempDir()
	gitRepo(t, work)
	_, parent, _ := checkParent(t, work, store, permission.FullAccess, "write:allowed/work.txt",
		sub.BriefFields{Title: "add a file", MachineCheck: sub.MachineCheck{Command: "printf ok", Paths: "allowed/**"}})

	op := awaitChild(t, parent, true)
	if op.Status != operation.StatusCompleted {
		t.Fatalf("child = %+v", op)
	}
	handle := childHandle(t, op)
	check := handle.Check
	if check == nil || !check.Passed || check.NotRun != "" || len(check.Reasons) != 0 {
		t.Fatalf("check = %+v", check)
	}
	if check.Command != "printf ok" || check.Exit != 0 || check.OutputTail != "ok" {
		t.Fatalf("check command = %+v", check)
	}
	if len(check.Changed) != 1 || check.Changed[0] != "allowed/work.txt" {
		t.Fatalf("changed = %v", check.Changed)
	}
	reviews := childReviews(t, parent, op.ID)
	if len(reviews) != 1 {
		t.Fatalf("reviews = %+v", reviews)
	}
	if review := reviews[0]; review.Decision != "accept" || review.By != sessionstore.ReviewByHarness || review.InputID != inbox.ID("machine-check:"+string(op.ID)) || review.ChildID != string(handle.ChildID) || review.Reason == "" {
		t.Fatalf("review = %+v", review)
	}
	peer, count := endedNotice(t, parent, op.ID)
	if count != 1 {
		t.Fatalf("ended notices = %d", count)
	}
	if !peer.AutoAccepted || peer.ReportIncluded || peer.ReportLocator != handle.FinishLocator {
		t.Fatalf("notice = %+v", peer)
	}
	want := fmt.Sprintf("Child %s \"add a file\" passed the machine check and the harness accepted it: 0 commit(s), 1 changed file(s), `printf ok` exit 0 in %.1fs. Report: subagent show %s", op.ID, check.Duration.Seconds(), op.ID)
	if peer.Text != want {
		t.Fatalf("notice text = %q, want %q", peer.Text, want)
	}
}

// A child that changed a path outside the check's globs, or whose command
// failed, is not accepted: the parent gets the full notice and the reason.
func TestFinishedChildFailingTheMachineCheckKeepsTheFullNotice(t *testing.T) {
	for _, tc := range []struct {
		name    string
		task    string
		command string
		paths   string
		reason  string
		exit    int
		tail    string
	}{
		{name: "outside the allowed paths", task: "write:other/outside.txt", command: "printf ran", paths: "allowed/**", reason: "outside the allowed paths: other/outside.txt"},
		{name: "command fails", task: "write:allowed/work.txt", command: "printf oops; exit 3", paths: "allowed/**", reason: "command exited with status 3", exit: 3, tail: "oops"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work, store := t.TempDir(), t.TempDir()
			gitRepo(t, work)
			_, parent, _ := checkParent(t, work, store, permission.FullAccess, tc.task,
				sub.BriefFields{Title: "fails the check", MachineCheck: sub.MachineCheck{Command: tc.command, Paths: tc.paths}})

			op := awaitChild(t, parent, true)
			if op.Status != operation.StatusCompleted {
				t.Fatalf("child = %+v", op)
			}
			handle := childHandle(t, op)
			check := handle.Check
			if check == nil || check.Passed || check.NotRun != "" || len(check.Reasons) == 0 || check.Reasons[0] != tc.reason {
				t.Fatalf("check = %+v", check)
			}
			if check.Exit != tc.exit {
				t.Fatalf("exit = %d, want %d", check.Exit, tc.exit)
			}
			if tc.tail != "" && check.OutputTail != tc.tail {
				t.Fatalf("output tail = %q, want %q", check.OutputTail, tc.tail)
			}
			if reviews := childReviews(t, parent, op.ID); len(reviews) != 0 {
				t.Fatalf("reviews = %+v", reviews)
			}
			peer, _ := endedNotice(t, parent, op.ID)
			if peer.AutoAccepted || !peer.ReportIncluded {
				t.Fatalf("notice = %+v", peer)
			}
			want := "Child " + string(op.ID) + " ended: completed\nSummary: child complete\nTests: helper\nMachine check failed: " + tc.reason
			if tc.exit != 0 {
				want += fmt.Sprintf(" (exit %d)", tc.exit)
			}
			if tc.tail != "" {
				want += "\n" + tc.tail + "\n(Full check output: subagent show " + string(op.ID) + ")"
			}
			if peer.Text != want {
				t.Fatalf("notice text = %q, want %q", peer.Text, want)
			}
		})
	}
}

// Outside Full Access the harness does not run the command with the parent's
// authority: the check is not run, and the parent is woken as before.
func TestMachineCheckIsNotRunOutsideFullAccess(t *testing.T) {
	for _, tc := range []struct {
		mode  permission.Mode
		label string
	}{{permission.ReadOnly, "Read Only"}, {permission.Ask, "Ask for Approval"}} {
		t.Run(tc.label, func(t *testing.T) {
			work, store := t.TempDir(), t.TempDir()
			gitRepo(t, work)
			marker := filepath.Join(work, "check-ran")
			_, parent, _ := checkParent(t, work, store, tc.mode, "write:allowed/work.txt",
				sub.BriefFields{Title: "not run", MachineCheck: sub.MachineCheck{Command: "printf ran > " + marker, Paths: "allowed/**"}})

			op := awaitChild(t, parent, true)
			if op.Status != operation.StatusCompleted {
				t.Fatalf("child = %+v", op)
			}
			check := childHandle(t, op).Check
			if check == nil || check.Passed || check.NotRun != "permission mode "+tc.label+" does not run commands without approval" {
				t.Fatalf("check = %+v", check)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("the check command ran outside Full Access", err)
			}
			if reviews := childReviews(t, parent, op.ID); len(reviews) != 0 {
				t.Fatalf("reviews = %+v", reviews)
			}
			peer, _ := endedNotice(t, parent, op.ID)
			if peer.AutoAccepted || !strings.HasSuffix(peer.Text, "\nMachine check not run: permission mode "+tc.label+" does not run commands without approval") {
				t.Fatalf("notice = %+v", peer)
			}
		})
	}
}

// The check runs only for a clean completion: a failed child, one that reports
// blockers, and a start without a machine check keep the existing notice.
func TestMachineCheckSkipsFailedBlockedAndUnaskedChildren(t *testing.T) {
	for _, tc := range []struct {
		name  string
		task  string
		check sub.MachineCheck
		state string
		want  string
	}{
		{name: "failed finish", task: "failed", check: sub.MachineCheck{Command: "printf ran > ran", Paths: "**"}, state: "failed",
			want: "Child HANDLE ended: failed\nSummary: child complete\nBlockers: cannot proceed"},
		{name: "blockers", task: "blocked", check: sub.MachineCheck{Command: "printf ran > ran", Paths: "**"}, state: "completed",
			want: "Child HANDLE ended: completed\nSummary: child blocked\nBlockers: needs a decision"},
		{name: "no machine check", task: "finish", state: "completed",
			want: "Child HANDLE ended: completed\nSummary: child complete\nTests: helper"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work, store := t.TempDir(), t.TempDir()
			gitRepo(t, work)
			_, parent, _ := checkParent(t, work, store, permission.FullAccess, tc.task, sub.BriefFields{Title: "skip", MachineCheck: tc.check})

			op := awaitChild(t, parent, true)
			if string(op.Status) != tc.state {
				t.Fatalf("child = %+v", op)
			}
			handle := childHandle(t, op)
			if handle.Check != nil {
				t.Fatalf("check = %+v", handle.Check)
			}
			if _, err := os.Stat(filepath.Join(work, "ran")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("the check command ran", err)
			}
			if reviews := childReviews(t, parent, op.ID); len(reviews) != 0 {
				t.Fatalf("reviews = %+v", reviews)
			}
			peer, _ := endedNotice(t, parent, op.ID)
			want := strings.ReplaceAll(tc.want, "HANDLE", string(op.ID))
			if peer.Text != want {
				t.Fatalf("notice = %q, want %q", peer.Text, want)
			}
			if peer.AutoAccepted {
				t.Fatalf("notice = %+v", peer)
			}
		})
	}
}

// An accepted child's notice and acceptance do not repeat when the parent's
// Host starts again: the notice keeps its ID and the record stays one.
func TestAcceptedChildKeepsOneNoticeAndOneReviewAcrossRestart(t *testing.T) {
	work, store := t.TempDir(), t.TempDir()
	gitRepo(t, work)
	h, parent, _ := checkParent(t, work, store, permission.FullAccess, "write:allowed/work.txt",
		sub.BriefFields{Title: "restart", MachineCheck: sub.MachineCheck{Command: "printf ok", Paths: "allowed/**"}})
	op := awaitChild(t, parent, true)
	peer, _ := endedNotice(t, parent, op.ID)
	if !peer.AutoAccepted {
		t.Fatalf("notice = %+v", peer)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := host.New(t.Context(), host.Config{Directory: store, Build: factory(sub.Config{Directory: store}, adapter(func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
		return llm.Response{}, nil
	}))})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	resumed, err := reopened.Resume(t.Context(), host.Options{ID: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		reviews := childReviews(t, resumed, op.ID)
		notices := 0
		var ids []inbox.ID
		view, err := resumed.Inspect(0, 512)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range view.History.Items {
			if input, ok := item.Data.(inbox.Input); ok && input.Kind == inbox.InputPeer {
				if peer, err := input.DecodePeerMessage(); err == nil && peer.Kind == "ended" && peer.Handle == string(op.ID) {
					notices++
					ids = append(ids, input.ID)
				}
			}
		}
		if notices != 1 || len(reviews) != 1 {
			t.Fatalf("after restart: notices=%+v reviews=%+v", ids, reviews)
		}
		if ids[0] != inbox.ID("ended:"+string(op.ID)) || reviews[0].InputID != inbox.ID("machine-check:"+string(op.ID)) {
			t.Fatalf("after restart: notice ID %q, review %+v", ids[0], reviews[0])
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A child that committed its work reports the commit, and a brief without a
// title keeps the notice readable without one.
func TestAcceptedNoticeNamesTheCommitAndOnlyUsesATitleWhenGiven(t *testing.T) {
	for _, tc := range []struct{ name, title string }{{"with a title", "commit the work"}, {"without a title", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			work, store := t.TempDir(), t.TempDir()
			gitRepo(t, work)
			_, parent, _ := checkParent(t, work, store, permission.FullAccess, "commit:allowed/work.txt",
				sub.BriefFields{Title: tc.title, MachineCheck: sub.MachineCheck{Command: "printf ok", Paths: "allowed/**"}})

			op := awaitChild(t, parent, true)
			handle := childHandle(t, op)
			check := handle.Check
			if check == nil || !check.Passed {
				t.Fatalf("check = %+v", check)
			}
			if len(check.Commits) != 1 || len(check.Commits[0]) != 7 {
				t.Fatalf("commits = %v", check.Commits)
			}
			peer, _ := endedNotice(t, parent, op.ID)
			if !peer.AutoAccepted || !strings.Contains(peer.Text, "1 commit(s) "+check.Commits[0]+", 1 changed file(s)") {
				t.Fatalf("notice = %q", peer.Text)
			}
			named := "Child " + string(op.ID) + " \"" + tc.title + "\" passed"
			if tc.title == "" {
				named = "Child " + string(op.ID) + " passed"
			}
			if !strings.HasPrefix(peer.Text, named) {
				t.Fatalf("notice = %q, want prefix %q", peer.Text, named)
			}
			if reviews := childReviews(t, parent, op.ID); len(reviews) != 1 || !strings.Contains(reviews[0].Reason, check.Commits[0]) {
				t.Fatalf("review = %+v", reviews)
			}
		})
	}
}
