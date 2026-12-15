package subagent

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent/machinecheck"
)

// checkFinishedChild runs the check the brief asked for against the work a
// child that finished cleanly left behind, keeps the result on the child's
// handle, and records the harness's acceptance when it passes. A child that
// ended some other way keeps the parent's existing wake-up instead.
func (m *Manager) checkFinishedChild(ctx context.Context, j *job, p Plan, state *operation.RemoteJobState) {
	check := p.Brief.MachineCheck
	var handle Handle
	if !check.Set() || len(state.Handle) == 0 || json.Unmarshal(state.Handle, &handle) != nil {
		return
	}
	if handle.Finish == nil || handle.Finish.Result.Status != "completed" || len(handle.Finish.Result.Blockers) != 0 {
		return
	}
	var result machinecheck.Result
	mode := permission.Mode("")
	if control := permission.ControllerFromContext(ctx); control != nil {
		mode = control.Snapshot().Mode
	}
	switch {
	// The harness runs the command with the parent's own authority, so it
	// needs the mode that runs commands without asking and a policy that
	// allows a process. Otherwise the parent is woken as before; no new
	// approval flow is opened for the check itself.
	case mode != permission.FullAccess || permission.FromContext(ctx).CheckProcess() != nil:
		result = machinecheck.Result{Command: check.Command, NotRun: "permission mode " + mode.Label() + " does not run commands without approval"}
	case handle.CheckStart == nil:
		result = machinecheck.Result{Command: check.Command, NotRun: "no git state was recorded when the child started"}
	default:
		result = machinecheck.Verify(ctx, m.childWorkspace(p), *handle.CheckStart, machinecheck.Check{Command: check.Command, Globs: check.Globs()})
	}
	if result.Passed {
		// A child stopped during the check ends canceled, as it would have
		// without one: its work is not accepted for a parent that canceled it.
		select {
		case <-j.cancel:
			return
		default:
		}
		// A pass the owner cannot record is not a pass: the parent still has
		// to decide, and the check's result says why it could not be kept.
		review := sessionstore.ChildReview{InputID: inbox.ID("machine-check:" + string(j.operation.ID)), Handle: string(handle.OperationID),
			ChildID: string(handle.ChildID), Decision: "accept", By: sessionstore.ReviewByHarness, Reason: machineCheckSummary(result)}
		if _, err := m.config.Owner.RecordChildReview(ctx, m.config.Owner.Generation, review); err != nil {
			result.Passed = false
			result.Reasons = append(result.Reasons, "the harness could not record the acceptance: "+err.Error())
		}
	}
	handle.Check = &result
	state.Handle, _ = json.Marshal(handle)
}

// childWorkspace is the directory the child ran in, the same one spawn used.
func (m *Manager) childWorkspace(p Plan) string {
	if p.Configuration != nil && p.Configuration.Workspace != "" {
		return p.Configuration.Workspace
	}
	return m.config.Templates[p.Template].Workspace
}

// machineCheckSummary is the one line a passed check carries: its commits, its
// changed files and how its command ended.
func machineCheckSummary(result machinecheck.Result) string {
	parts := []string{fmt.Sprintf("%d commit(s)", len(result.Commits))}
	if len(result.Commits) > 0 {
		parts[0] += " " + strings.Join(result.Commits, ", ")
	}
	parts = append(parts, fmt.Sprintf("%d changed file(s)", len(result.Changed)), fmt.Sprintf("`%s` exit %d in %.1fs", result.Command, result.Exit, result.Duration.Seconds()))
	return strings.Join(parts, ", ")
}

// machineCheckText is how an ended notice reports a check that did not
// accept the child's work: why, its status, and the end of its output. A
// passed check is reported by acceptedText instead.
func machineCheckText(handle Handle, id operation.ID) string {
	check := handle.Check
	if check == nil || check.Passed {
		return ""
	}
	if check.NotRun != "" {
		return "\nMachine check not run: " + check.NotRun
	}
	text := "\nMachine check failed"
	if len(check.Reasons) > 0 {
		text += ": " + strings.Join(check.Reasons, "; ")
	}
	if check.Exit != 0 {
		text += fmt.Sprintf(" (exit %d)", check.Exit)
	}
	if tail := lastOutputLines(check.OutputTail, 20); tail != "" {
		text += "\n" + tail + "\n(Full check output: subagent show " + string(id) + ")"
	}
	return text
}

// acceptedText is the one line that replaces the full report when the harness
// checked the work and accepted it: the parent needs the facts, not a turn.
func acceptedText(id operation.ID, handle Handle) string {
	check := handle.Check
	title := ""
	if handle.Brief != nil && strings.TrimSpace(handle.Brief.Fields.Title) != "" {
		title = " \"" + handle.Brief.Fields.Title + "\""
	}
	counts := machineCheckSummary(*check)
	return "Child " + string(id) + title + " passed the machine check and the harness accepted it: " + counts +
		". Report: subagent show " + string(id)
}

// lastOutputLines keeps the last limit lines of a command's output.
func lastOutputLines(text string, limit int) string {
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return strings.Join(lines, "\n")
}
