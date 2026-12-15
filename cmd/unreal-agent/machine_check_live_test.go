//go:build linux || darwin

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/profile"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

// liveMachineCheckModel is the worker model the check runs on (OpenCode Go).
const liveMachineCheckModel = "deepseek-v4.1-flash"

// TestLiveMachineCheck checks the 1-A..1-E2 behavior with the real models
// (DESIGN-cost-down-1-20261208.md, 測る（1-F）): a parent on Claude Code starts
// workers on OpenCode Go whose briefs carry a machine check; a passing child is
// accepted by the harness and reaches the idle parent as one line on its next
// request instead of waking it, and a failing child wakes it with the reason.
// One child runs at a time (MaxActiveChildren 1), so each child's changes are
// its own: the check compares the work root with the history it started from.
// It runs only with UNREAL_LIVE_CLAUDE=1 and UNREAL_LIVE_OPENCODE_GO=1, uses
// the signed-in subscription and the stored OpenCode Go key, and never reads
// the key itself.
func TestLiveMachineCheck(t *testing.T) {
	if os.Getenv("UNREAL_LIVE_CLAUDE") != "1" || os.Getenv("UNREAL_LIVE_OPENCODE_GO") != "1" {
		t.Skip("set UNREAL_LIVE_CLAUDE=1 and UNREAL_LIVE_OPENCODE_GO=1 to check a machine check with the real models")
	}
	lead, err := discoverClaudeAgent(t.Context(), serveConfiguration{}, os.Getenv)
	if err != nil {
		t.Fatal("the Claude Code route: ", err)
	}
	lead.Provider.Model.ID = "claude-haiku-5-5"
	if model := strings.TrimSpace(os.Getenv("UNREAL_LIVE_CLAUDE_MODEL")); model != "" {
		lead.Provider.Model.ID = model
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	credentials := filepath.Join(home, ".local", "state", "unreal-agent", "credentials")

	binary := testCLI(t, true)
	directory := privateCLIDirectory(t)
	workspace := filepath.Join(directory, "work")
	liveMachineCheckRepo(t, workspace)
	modelFile := filepath.Join(directory, "subagent-model.json")
	roles := `{"Version":2,"Roles":{"lead":{"Provider":"opencode-go","Model":"` + liveMachineCheckModel + `","Effort":"high"},` +
		`"worker":{"Provider":"opencode-go","Model":"` + liveMachineCheckModel + `","Effort":"high"},` +
		`"collector":{"Provider":"opencode-go","Model":"` + liveMachineCheckModel + `","Effort":"high"}}}`
	if err = os.WriteFile(modelFile, []byte(roles), 0600); err != nil {
		t.Fatal(err)
	}
	maximum := permission.Config{Tools: tool.StaticNames(), FilesystemUnrestricted: true, NetworkUnrestricted: true, ProcessMode: permission.ProcessUnrestricted}
	cfg := serveConfiguration{
		Launcher: &normalLauncherConfig{Version: 1, CodexDisabled: true, ClaudeDisabled: true},
		Runtime: agentrunner.RuntimeIdentity{Version: 1, Provider: lead.Provider, Claude: lead.Claude, Profile: profile.Default(), Workspace: workspace,
			SystemPrompt: "You are a coding agent working in this workspace.", ReasoningEffort: lead.ReasoningEffort},
		Permissions:       maximum,
		PermissionModes:   &permission.ModesConfig{Enabled: true, Maximum: &maximum},
		MaxActiveChildren: 1,
	}
	const id = session.ID("machine-check")
	client, _ := startMultiChildCLIEnvironment(t, binary, cfg, directory, 20*time.Minute, os.Environ(),
		"--credential-directory", credentials, "--subagent-model-file", modelFile)
	view, err := client.Open(t.Context(), host.Create, id)
	if err != nil {
		t.Fatal(err)
	}
	control, err := client.WatchPermissions(t.Context(), id, view.Generation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(control.Cancel)
	// The harness runs the check with the parent's own authority, so the
	// Session must be in Full Access.
	setGatewayHumanMode(t, control, permission.FullAccess)
	sessions := filepath.Join(directory, "sessions")
	// The call and token counts are this check's evidence, so they are emitted
	// even when the run stops early: this cleanup is registered after the
	// Host's own, so it runs before the Host is stopped.
	run := &liveMachineCheckRun{}
	t.Cleanup(func() { run.report(t, client, id, sessions) })

	first := fmt.Sprintf(`Start exactly two workers yourself now, with the machine check, and then end your turn at once. Do not start a lead. Run these two commands exactly as written and change nothing in them; after them run no other command, read no file and start no other child:

%s subagent start --template worker-high --check-command 'grep -qx hello a.txt' --check-paths a.txt <<'EOF'
Title: A
Write hello as one line to a.txt, then run: git add a.txt && git commit -m A. Change no other file.
EOF

%s subagent start --template worker-high --check-command 'grep -qx world b.txt' --check-paths b.txt <<'EOF'
Title: B
Write world as one line to b.txt, then run: git add b.txt && git commit -m B. Change no other file.
EOF`, binary, binary)
	submitInteractive(t, client, view, "machine-check-1", first)
	view, calls := liveMachineCheckTurn(t, client, id, 0, 10*time.Minute)
	firstCalls := len(calls)
	t.Logf("the first request made %d parent call(s)", firstCalls)

	starts := map[string]operation.ID{}
	for _, name := range []string{"a.txt", "b.txt"} {
		starts[name] = liveMachineCheckStart(t, client, id, name, 5*time.Minute)
		run.add(strings.TrimSuffix(name, ".txt"), starts[name])
	}
	handles := map[string]subagent.Handle{}
	for _, name := range []string{"a.txt", "b.txt"} {
		handles[name], _ = liveMachineCheckAwait(t, client, id, starts[name], 10*time.Minute)
		check := handles[name].Check
		if check == nil || !check.Passed {
			t.Fatalf("%s did not pass its machine check: %+v", name, check)
		}
	}
	view = liveMachineCheckView(t, client, id)
	calls = liveMachineCheckCalls(view)
	if len(calls) != firstCalls {
		t.Fatalf("a passed child woke the parent: %d model call(s), want %d", len(calls), firstCalls)
	}
	accepted := liveMachineCheckAccepts(view)
	for _, name := range []string{"a.txt", "b.txt"} {
		review, ok := accepted[string(starts[name])]
		if !ok || review.Decision != "accept" || review.By != sessionstore.ReviewByHarness {
			t.Fatalf("%s has no harness acceptance: %+v (all %+v)", name, review, accepted)
		}
	}
	state := liveMachineCheckState(t, client, id)
	for _, name := range []string{"a.txt", "b.txt"} {
		row, ok := state.DoneWhileIdle.Current[string(starts[name])]
		if !ok || strings.Contains(row.Line, "\n") || !strings.Contains(row.Line, "passed the machine check") {
			t.Fatalf("%s left no one-line idle notice: %+v (all %+v)", name, row, state.DoneWhileIdle)
		}
	}
	if len(state.DoneWhileIdle.Current) != 2 {
		t.Fatalf("the unread notices are %+v", state.DoneWhileIdle)
	}

	second := fmt.Sprintf(`Start one more worker yourself now, with the machine check, then end your turn at once. Do not start a lead. Run this command exactly as written and change nothing:

%s subagent start --template worker-high --check-command 'true' --check-paths c.txt <<'EOF'
Title: C
Run exactly these three commands in the workspace, one after another: printf 'c\n' > c.txt ; printf 'outside\n' > outside.txt ; git add -A && git commit -m C. Both files must exist; do not skip either one and change nothing else.
EOF`, binary)
	submitInteractive(t, client, view, "machine-check-2", second)
	view, calls = liveMachineCheckTurn(t, client, id, firstCalls, 10*time.Minute)
	secondCalls := len(calls)
	for _, name := range []string{"a.txt", "b.txt"} {
		notices := liveMachineCheckNotices(t, view)[string(starts[name])]
		if len(notices) != 1 {
			t.Fatalf("%s reached the parent %d time(s), want once: %+v", name, len(notices), notices)
		}
		if !notices[0].AutoAccepted || notices[0].ReportIncluded || strings.Contains(notices[0].Text, "\n") ||
			!strings.Contains(notices[0].Text, "passed the machine check and the harness accepted it") {
			t.Fatalf("%s is not the one-line accepted notice: %+v", name, notices[0])
		}
	}
	state = liveMachineCheckState(t, client, id)
	if len(state.DoneWhileIdle.Current) != 0 || state.DoneWhileIdle.Processed.Count != 2 {
		t.Fatalf("the read notices did not settle: %+v", state.DoneWhileIdle)
	}

	c := liveMachineCheckStart(t, client, id, "c.txt", 5*time.Minute)
	run.add("C", c)
	failed, end := liveMachineCheckAwait(t, client, id, c, 10*time.Minute)
	view = liveMachineCheckView(t, client, id)
	// C ends either way: a clean Finish is checked and rejected for the file
	// outside its paths, and any other end keeps the full report that has
	// always woken the parent. Both are recorded here.
	ending := ""
	if check := failed.Check; check != nil {
		if check.Passed || !slices.ContainsFunc(check.Reasons, func(reason string) bool {
			return strings.Contains(reason, "outside the allowed paths: outside.txt")
		}) {
			t.Fatalf("C was not rejected for writing outside its paths (status %s): %+v", end.Status, check)
		}
		notices := liveMachineCheckNotices(t, view)[string(c)]
		if len(notices) != 1 || notices[0].AutoAccepted ||
			!strings.Contains(notices[0].Text, "Machine check failed: outside the allowed paths: outside.txt") {
			t.Fatalf("C's notice does not carry the failure: %+v", notices)
		}
		ending = "the check ran and failed for outside the allowed paths: outside.txt"
	} else {
		result := sessionstore.FinishResult{Status: "no Finish record"}
		if failed.Finish != nil {
			result = failed.Finish.Result
		}
		if result.Status == "completed" && len(result.Blockers) == 0 {
			t.Fatalf("C ended %s with no machine check and a clean Finish: %+v", end.Status, result)
		}
		t.Logf("C ended %s with no machine check: finish status %q, blockers %v, summary %q",
			end.Status, result.Status, result.Blockers, liveMachineCheckHead(result.Summary, 200))
		notices := liveMachineCheckNotices(t, view)[string(c)]
		if len(notices) != 1 || notices[0].AutoAccepted || !strings.Contains(notices[0].Text, " ended: ") {
			t.Fatalf("C's ended notice is not the full report: %+v", notices)
		}
		ending = fmt.Sprintf("no machine check: the Finish was %q with %d blocker(s), so the parent got the full ended report", result.Status, len(result.Blockers))
	}
	t.Logf("C's ending: %s", ending)
	if _, ok := liveMachineCheckAccepts(view)[string(c)]; ok {
		t.Fatal("the harness accepted a failed child")
	}
	view, calls = liveMachineCheckTurn(t, client, id, secondCalls, 10*time.Minute)
	t.Logf("the failing child woke the parent: %d -> %d model call(s)", secondCalls, len(calls))

	run.report(t, client, id, sessions)
}

// liveMachineCheckRun records what the check has started, so its calls and
// tokens can be reported from a cleanup when the run stops early.
type liveMachineCheckRun struct {
	children []liveMachineCheckChild
	reported bool
}

type liveMachineCheckChild struct {
	label  string
	handle operation.ID
}

func (r *liveMachineCheckRun) add(label string, handle operation.ID) {
	r.children = append(r.children, liveMachineCheckChild{label: label, handle: handle})
}

// report logs the parent's calls with their tokens and each child's calls. It
// runs once: from the end of the check, or from its cleanup if that is not
// reached.
func (r *liveMachineCheckRun) report(t *testing.T, c *gateway.Client, id session.ID, sessions string) {
	t.Helper()
	if r.reported {
		return
	}
	r.reported = true
	ctx := context.WithoutCancel(t.Context())
	view, err := c.Inspect(ctx, id, 0, 512)
	if err != nil {
		t.Logf("parent: the recorded calls could not be read: %v", err)
	} else {
		liveMachineCheckLogCalls(t, "parent", liveMachineCheckCalls(view))
	}
	for _, child := range r.children {
		liveMachineCheckLogChild(t, sessions, id, child.handle, child.label+" ("+string(subagent.ChildID(id, child.handle))+")")
	}
}

// liveMachineCheckHead is text cut to n characters, so a long summary stays
// readable in the log.
func liveMachineCheckHead(text string, n int) string {
	if runes := []rune(text); len(runes) > n {
		return string(runes[:n]) + "..."
	}
	return text
}

// liveMachineCheckRepo is the work root: a git repository with one commit, so
// each child's changes are compared against its own start.
func liveMachineCheckRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "-q")
	git("config", "user.name", "Live Check")
	git("config", "user.email", "live-check@example.invalid")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "base.txt")
	git("commit", "-q", "-m", "base")
}

// liveMachineCheckView reads the whole recorded history, as the live checks do.
func liveMachineCheckView(t *testing.T, c *gateway.Client, id session.ID) host.View {
	t.Helper()
	// The report reads the history from a cleanup as well, after t.Context()
	// is canceled, so the read keeps its values but drops the cancellation.
	view, err := c.Inspect(context.WithoutCancel(t.Context()), id, 0, 512)
	if err != nil {
		t.Fatal("inspect: ", err)
	}
	if view.Failure != "" {
		t.Fatal("the live Session failed: ", view.Failure)
	}
	return view
}

// liveMachineCheckStart is the handle of the parent's start whose machine check
// names path. The test gives each child its paths in the request text.
func liveMachineCheckStart(t *testing.T, c *gateway.Client, id session.ID, path string, timeout time.Duration) operation.ID {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		view := liveMachineCheckView(t, c, id)
		for _, op := range view.Operations {
			if op.Type != operation.TypeRemoteJob {
				continue
			}
			p, err := subagent.DecodePlan(op)
			if err == nil && p.Action == "start" && p.ParentID == id && strings.Contains(p.Brief.MachineCheck.Paths, path) {
				return op.ID
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the parent started no child for %s", path)
		}
		time.Sleep(2 * time.Second)
	}
}

// liveMachineCheckAwait waits until the child ends and returns its handle and
// its last recorded status, so a missing check can be read with its cause.
func liveMachineCheckAwait(t *testing.T, c *gateway.Client, id session.ID, handle operation.ID, timeout time.Duration) (subagent.Handle, operation.Operation) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		op, err := c.Operation(t.Context(), id, handle)
		if err != nil {
			t.Fatal("operation: ", err)
		}
		if op.Status == operation.StatusCompleted || op.Status == operation.StatusFailed || op.Status == operation.StatusCanceled {
			h, err := subagent.DecodeHandle(op)
			if err != nil {
				t.Fatalf("the child's handle: %v", err)
			}
			state, _ := operation.DecodeRemoteJobState(op)
			t.Logf("child %s ended %s (error %q, finish %+v)", handle, op.Status, state.TerminalError, h.Finish)
			return h, op
		}
		if time.Now().After(deadline) {
			t.Fatalf("child %s did not end: %s", handle, op.Status)
		}
		time.Sleep(2 * time.Second)
	}
}

// liveMachineCheckCalls are the parent's model calls, in recorded order.
func liveMachineCheckCalls(view host.View) []sessionstore.ModelResponse {
	var calls []sessionstore.ModelResponse
	for _, item := range view.History.Items {
		if r, ok := item.Data.(sessionstore.ModelResponse); ok {
			calls = append(calls, r)
		}
	}
	return calls
}

// liveMachineCheckTurn waits for one more turn to end: a new response that
// makes no tool call, with no model running.
func liveMachineCheckTurn(t *testing.T, c *gateway.Client, id session.ID, after int, timeout time.Duration) (host.View, []sessionstore.ModelResponse) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		view := liveMachineCheckView(t, c, id)
		calls := liveMachineCheckCalls(view)
		if len(calls) > after && view.Progress == nil {
			text := ""
			for _, output := range calls[len(calls)-1].Response.Output {
				switch data := output.Data.(type) {
				case llm.ToolCall:
					text = ""
				case llm.Message:
					text += data.Text
				}
			}
			if strings.TrimSpace(text) != "" {
				t.Logf("the parent answered: %q", text)
				return view, calls
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the parent made no turn past call %d (now %d)", after, len(calls))
		}
		time.Sleep(2 * time.Second)
	}
}

// liveMachineCheckAccepts are the reviews recorded for each child handle.
func liveMachineCheckAccepts(view host.View) map[string]sessionstore.ChildReview {
	reviews := map[string]sessionstore.ChildReview{}
	for _, item := range view.History.Items {
		if r, ok := item.Data.(sessionstore.HostRecord); ok && r.Kind == sessionstore.HostChildReview && r.ChildReview != nil {
			reviews[r.ChildReview.Handle] = *r.ChildReview
		}
	}
	return reviews
}

// liveMachineCheckNotices are the ended notices the parent recorded per handle.
func liveMachineCheckNotices(t *testing.T, view host.View) map[string][]inbox.PeerMessage {
	t.Helper()
	notices := map[string][]inbox.PeerMessage{}
	for _, item := range view.History.Items {
		input, ok := item.Data.(inbox.Input)
		if !ok || input.Kind != inbox.InputPeer {
			continue
		}
		peer, err := input.DecodePeerMessage()
		if err != nil || peer.Kind != "ended" {
			continue
		}
		notices[peer.Handle] = append(notices[peer.Handle], peer)
	}
	return notices
}

// liveMachineCheckState is the Session's current state record (L2).
func liveMachineCheckState(t *testing.T, c *gateway.Client, id session.ID) contextstate.State {
	t.Helper()
	result, err := c.ContextCommand(t.Context(), id, "", "", contextstate.Command{Action: contextstate.Show, Args: []byte("{}")})
	if err != nil {
		t.Fatal("state show: ", err)
	}
	if result.State == nil {
		t.Fatal("state show returned no state")
	}
	return *result.State
}

// liveMachineCheckLogCalls logs each of the parent's calls and its tokens:
// input counts cache reads and writes, so the missed part is the difference.
func liveMachineCheckLogCalls(t *testing.T, label string, calls []sessionstore.ModelResponse) {
	t.Helper()
	t.Logf("%s: %d model call(s)", label, len(calls))
	for i, call := range calls {
		u := call.Response.Usage
		t.Logf("%s call %d: input %d (cache read %d, cache write %d, missed %d), output %d",
			label, i+1, u.InputTokens, u.CachedInputTokens, u.CacheWriteInputTokens, u.InputTokens-u.CachedInputTokens, u.OutputTokens)
	}
}

// liveMachineCheckLogChild logs one child's model calls and tokens.
func liveMachineCheckLogChild(t *testing.T, sessions string, parent session.ID, handle operation.ID, label string) {
	t.Helper()
	child, err := subagent.ReadChildSnapshot(context.WithoutCancel(t.Context()), sessions, subagent.ChildID(parent, handle))
	if err != nil {
		t.Logf("%s: cannot read the child: %v", label, err)
		return
	}
	var calls int
	var input, cached, write, output int64
	for _, item := range child.View.History.Items {
		if r, ok := item.Data.(sessionstore.ModelResponse); ok {
			calls++
			u := r.Response.Usage
			input, cached, write, output = input+u.InputTokens, cached+u.CachedInputTokens, write+u.CacheWriteInputTokens, output+u.OutputTokens
		}
	}
	t.Logf("%s: %d model call(s), input %d (cache read %d, cache write %d, missed %d), output %d",
		label, calls, input, cached, write, input-cached, output)
}
