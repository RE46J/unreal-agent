package copilotagent

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

// ranPrefix starts the message the model reads after Unreal ran a shell
// command the Copilot CLI refused on its own (U22); claudeagent's note after
// Claude Code refused one starts the same way.
const ranPrefix = "Unreal Agent handled"

// codeDenied is the tool.execution_complete error code of a refused call,
// whether Unreal's gate, the CLI's permission request or the CLI's own rules
// refused it (cli/NOTES-cli-checks.md §5, 2026-12-07).
const codeDenied = "denied"

// markDenied notes a call Unreal denied, before the CLI reports it: its gate
// said so, or Unreal's permission answer rejected the call. The answer comes
// from its own goroutine, so the mark is kept under a mutex, as claudeagent's
// markDenied is.
func (t *turn) markDenied(callID string) {
	if callID == "" {
		return
	}
	t.deniedMu.Lock()
	defer t.deniedMu.Unlock()
	t.denied[callID] = true
}

// deniedByUnreal reports the mark markDenied left.
func (t *turn) deniedByUnreal(callID string) bool {
	t.deniedMu.Lock()
	defer t.deniedMu.Unlock()
	return t.denied[callID]
}

// markCLIDenied notes a call the CLI's permission request refused:
// permission.completed with a kind that does not start with approved.
func (t *turn) markCLIDenied(callID string) {
	if callID == "" {
		return
	}
	t.cliDenied[callID] = true
}

// completedRefusal is the call permission.completed refused: its own
// toolCallId, or the call of the request it answers, which permission.requested
// named. An approval of any kind leaves the call alone.
func (t *turn) completedRefusal(d permissionCompletedData) string {
	if strings.HasPrefix(d.Result.Kind, permissionApproved) {
		return ""
	}
	return first(d.ToolCallID, t.requestCall[d.RequestID])
}

// refusedByRules reports a shell call the Copilot CLI's own rules refused: its
// tool.execution_complete failed with the code denied, and neither Unreal (its
// gate or its permission answer) nor the CLI's permission request refused it.
// The refusal's wording is not read, so a rule that changes is still followed
// (U26). A call whose preToolUse never reached Unreal is not one of these
// either: a user's own preToolUse hook runs before Unreal's and stops the call
// before it (cli/NOTES-cli-checks.md §4), so Unreal runs nothing it decided.
// The command and the directory come from that preToolUse.
func (t *turn) refusedByRules(a *toolActivity, d toolCompleteData) bool {
	if !shellTool(a.name) || !a.shellHook || d.Success || d.Error == nil || d.Error.Code != codeDenied || t.deniedByUnreal(a.id) || t.cliDenied[a.id] {
		return false
	}
	a.refused = true
	return true
}

// shellTool reports a tool the CLI runs in a shell. claudeagent treats Bash
// and PowerShell alike; this CLI has been seen to send only bash
// (2026-12-07), and the other name costs nothing.
func shellTool(name string) bool { return name == toolBash || name == toolPowerShell }

// toolPowerShell is the CLI's other shell tool.
const toolPowerShell = "powershell"

// refusedBatch is the refused calls of the earliest batch whose calls have all
// had their tool.execution_complete, and reports whether that batch is done:
// the whole batch finishes before session.abort cuts the CLI, so its results
// stay in its conversation (NOTES §10, case C). It takes the batch, so one
// batch is continued once; a later message's batch is its own.
//
// A refused call no assistant.message named belongs to no batch, and is taken
// as it is, so it is neither run twice nor dropped; the tools read so far are
// then the batch, and it is done once all of them are.
func (t *turn) refusedBatch() (refused []*toolActivity, finished bool) {
	if len(t.batches) > 0 {
		for _, id := range t.batches[0] {
			a := t.tools[id]
			if a == nil || !a.done {
				return nil, false
			}
			if a.refused && !a.handed {
				refused = append(refused, a)
			}
		}
		t.batches = t.batches[1:]
		finished = true
	} else {
		finished = true
		for _, id := range t.toolOrder {
			a := t.tools[id]
			if !a.done {
				finished = false
				continue
			}
			if a.refused && !a.handed {
				refused = append(refused, a)
			}
		}
	}
	for _, a := range refused {
		a.handed = true
	}
	return refused, finished
}

// refusedForU22 is refusedBatch for the turn's wait: an idle the CLI aborted on
// its own ends the turn as it always did, so its calls stay where they are.
func (t *turn) refusedForU22() ([]*toolActivity, bool) {
	if t.aborted {
		return nil, false
	}
	return t.refusedBatch()
}

// handOff runs the shell calls the Copilot CLI's own rules refused in Unreal's
// own shell and records them as Unreal's calls (U22): one response, as stage
// 2-B records a call the CLI ran, with the same CallID under tool.BashName, so
// Unreal's permission mode decides it (U17). It returns the message the CLI
// reads, one note per command; a batch of a window boundary that refused
// nothing records nothing.
func (t *turn) handOff(refused []*toolActivity) (string, error) {
	if err := t.ctx.Err(); err != nil {
		return "", err
	}
	if len(refused) == 0 {
		return "", nil
	}
	commands := make(map[string]string, len(refused))
	var calls []llm.Item
	for _, a := range refused {
		command := cmp.Or(a.shellCommand, argsFields(jsontext.Value(a.arguments)).Command)
		arguments, err := json.Marshal(map[string]string{"command": inDirectory(a.cwd, t.directory, command)})
		if err != nil {
			t.fail(fmt.Errorf("run the shell commands the Copilot CLI refused: %w", err))
			return "", err
		}
		commands[a.id] = command
		calls = append(calls, llm.Item{ProviderID: itemPrefix + a.id, Type: llm.ItemToolCall,
			Data: llm.ToolCall{CallID: a.id, Name: tool.BashName, Arguments: string(arguments)}})
	}
	model := cmp.Or(t.actual, t.model.ID)
	usage, generation := t.takeSteps().report(model)
	response := llm.Response{ID: uuid.New().String(), Model: model, Stop: llm.StopComplete, FirstRequestUsage: t.takeFirst(),
		Output: append(t.takeOutput(), calls...), Usage: usage, Generation: generation}
	outcomes, err := t.opt.Tools(t.ctx, response)
	if err != nil {
		err = fmt.Errorf("record Copilot CLI tool calls: %w", err)
		t.fail(err)
		return "", err
	}
	byID := make(map[string]llm.ToolOutcome, len(outcomes))
	for _, outcome := range outcomes {
		byID[outcome.Result.CallID] = outcome
	}
	var notes []string
	for _, a := range refused {
		a.recorded = true
		var parts []string
		for _, output := range byID[a.id].Result.Output {
			if output.Kind == llm.ToolResultText {
				parts = append(parts, output.Value)
			}
		}
		result := strings.Join(parts, "\n")
		if result == "" {
			result = "(no output)"
		}
		notes = append(notes, fmt.Sprintf("%s `%s` in its own shell, because the Copilot CLI refused it. Unreal Agent's result (approval and execution):\n%s", ranPrefix, commands[a.id], result))
	}
	// A wait for a child is over once its call is recorded, as after stage
	// 2-B's record.
	if t.opt.BeginTools != nil && t.ctx.Err() == nil {
		if err := t.opt.BeginTools(t.ctx, false); err != nil {
			t.fail(err)
			return "", err
		}
	}
	return strings.Join(notes, "\n\n"), nil
}

// continueAfterAbort cuts the CLI's batch with session.abort and, at the
// aborted session.idle after it, sends the text resume returns to the same
// conversation, in the same Respond. resume runs between the abort and the
// send: U22 runs the command the CLI refused in Unreal's shell there. The
// input that arrived meanwhile goes with the message, as it does after a call
// (steering), and a window boundary the Host asks for there sends nothing: the
// conversation ends where it is. An abort Unreal sent itself is not a failure;
// the user's cancellation or the end of ctx still is.
func (t *turn) continueAfterAbort(ctx context.Context, abortWait time.Duration, resume func() (string, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.idle, t.aborted = false, false
	t.abort(abortWait)
	if err := ctx.Err(); err != nil {
		return err
	}
	if !t.idle {
		return &Error{Code: "turn_failed", Message: "the Copilot CLI did not stop after session.abort"}
	}
	message, err := resume()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if notes, ok := t.steering(); ok && len(notes) > 0 {
		if message != "" {
			notes = append([]string{message}, notes...)
		}
		message = strings.Join(notes, "\n\n")
	}
	if t.windowStopped {
		// The window ends here: the conversation gets no further message. The
		// idle stays, so run returns the window boundary rather than reading
		// the abort Unreal sent as a failure.
		t.aborted = false
		return nil
	}
	if err := t.p.call(ctx, methodSessionSend, sendParams{SessionID: t.session, Prompt: message}, nil); err != nil {
		return rpcFailure(ctx, err, "send_failed")
	}
	t.idle, t.aborted = false, false
	return nil
}

// inDirectory runs a command the CLI refused where the CLI's shell was, not
// where Unreal's Bash starts. Copied from claudeagent's inDirectory.
func inDirectory(cwd, workspace, command string) string {
	if cwd == "" || cwd == workspace {
		return command
	}
	return "cd '" + strings.ReplaceAll(cwd, "'", `'\''`) + "' && " + command
}
