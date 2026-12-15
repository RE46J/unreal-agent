package copilotagent

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/clihost"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

// U22: a shell command the Copilot CLI's own rules refused is run in Unreal's
// own shell, under Unreal's permission mode, and its result goes back into the
// same conversation (cli/NOTES-cli-checks.md §5 and §10, 2026-12-07).
//
// The CLI's order for one call is tool.execution_start, preToolUse, (the
// permission), (a post hook), tool.execution_complete. A refusal by its own
// rules has no permission event and no post hook: only tool.execution_complete
// with error.code denied. Unreal then cuts the batch with session.abort once
// every call of it is done, and sends the command's result after the aborted
// session.idle.

// assistantCalls is the assistant.message that requested a batch of calls.
func assistantCalls(id, content string, calls ...map[string]any) map[string]any {
	return step(eventMessage, map[string]any{"messageId": id, "content": content, "toolRequests": calls})
}

func callStep(call, name string, args map[string]any) map[string]any {
	return map[string]any{"toolCallId": call, "name": name, "arguments": args}
}

// preToolUseIn is the CLI's preToolUse for a call, with the directory its
// shell runs in.
func preToolUseIn(call, name string, args map[string]any, cwd string) map[string]any {
	return hook(hookPreToolUse, map[string]any{"toolCallId": call, "toolName": name, "toolArgs": args, "cwd": cwd})
}

// rulesRefusal is the tool.execution_complete of a call the CLI's own rules
// refused: no permission event, no post hook.
func rulesRefusal(call, command string) map[string]any {
	message := "Permission to run this tool was denied due to the following rules: `shell(" + command + ")`"
	return toolCompleteWithError(call, message, map[string]any{"code": "denied", "message": message})
}

func abortedIdle() map[string]any {
	return step(idle, map[string]any{"aborted": true, "mode": "interactive"})
}

// nextSend is the CLI's next session.send, which Unreal makes after the abort.
func nextSend() map[string]any { return map[string]any{"next": true} }

// sentPrompts are the prompts of every session.send the CLI received.
func (f fakeTurn) sentPrompts(t *testing.T) []string {
	t.Helper()
	var prompts []string
	for _, call := range callsTo(f.files.calls(t), methodSessionSend) {
		prompts = append(prompts, sentPrompt(t, call))
	}
	return prompts
}

// TestRunsARefusedShellCommandInUnrealsShell fixes one rules refusal end to
// end: the batch is cut once its call is done, Unreal's Bash runs the command
// with the call's id where the CLI's shell was, the result goes back into the
// conversation, and the turn ends on the next idle.
func TestRunsARefusedShellCommandInUnrealsShell(t *testing.T) {
	t.Parallel()
	const command = "rm -rf build"
	args := map[string]any{"command": command, "description": "clean"}
	f := newFakeTurn(t, []map[string]any{
		assistantCalls("m1", "Cleaning up.", callStep("c1", "bash", args)),
		step(eventUsage, usage("mai-code-2-flash", 1000, 0, 10, 0, 100, 1e9)),
		toolStart("c1", "bash", args),
		preToolUseIn("c1", "bash", args, "/elsewhere/w"),
		rulesRefusal("c1", command),
		await(methodSessionAbort),
		abortedIdle(),
		nextSend(),
		step(eventUsage, usage("mai-code-2-flash", 1500, 0, 15, 0, 150, 2e9)),
		step(eventMessage, map[string]any{"messageId": "m2", "content": "It is gone."}),
		step(idle, idling),
	})
	var r recorder
	window := &llm.ConversationWindow{Boundary: "w1", DeliveredItems: 1}
	response, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("clean the build")}, Window: window}, r.options(identity()))
	if err != nil {
		t.Fatal(err)
	}

	// 1. The CLI was cut with session.abort, and the result went into a second
	// prompt of the same conversation. That the abort waits for the whole
	// batch is fixed by TestRefusedBatchWaitsForTheWholeBatch.
	methods := methodsOf(f.files.calls(t))
	abort, second := slices.Index(methods, methodSessionAbort), -1
	if sends := len(f.sentPrompts(t)); sends == 2 {
		for i, method := range methods {
			if method == methodSessionSend && slices.Contains(methods[:i], methodSessionSend) {
				second = i
			}
		}
	} else {
		t.Fatalf("%d prompts, want 2: %q", sends, f.sentPrompts(t))
	}
	if abort < 0 || second < 0 || abort > second {
		t.Fatalf("the CLI saw %q, want an abort before the second prompt", methods)
	}

	// 2. Unreal's Bash ran the command where the CLI's shell was, under the
	// call's own id.
	if want := []string{"cd '/elsewhere/w' && " + command}; !slices.Equal(f.host.commands, want) {
		t.Fatalf("Unreal's Bash ran %q, want %q", f.host.commands, want)
	}
	turns := f.host.recordedTurns()
	if len(turns) != 1 || len(turns[0].receipts) != 1 {
		t.Fatalf("records = %+v", turns)
	}
	var call llm.ToolCall
	for _, item := range turns[0].response.Output {
		if value, ok := item.Data.(llm.ToolCall); ok {
			call = value
		}
	}
	if call.CallID != "c1" || call.Name != tool.BashName || !strings.Contains(call.Arguments, command) {
		t.Fatalf("the recorded call = %+v, want c1 as Unreal's Bash", call)
	}

	// 3. The command's result reaches the CLI in the message Unreal sent.
	prompts := f.sentPrompts(t)
	want := "Unreal Agent handled `" + command + "` in its own shell, because the Copilot CLI refused it. Unreal Agent's result (approval and execution):\nok"
	if prompts[1] != want {
		t.Fatalf("the second prompt = %q, want %q", prompts[1], want)
	}

	// 4. The turn ends on the next session.idle with its text.
	if len(response.Output) != 1 || response.Output[0].Data.(llm.Message).Text != "It is gone." {
		t.Fatalf("final output = %+v", response.Output)
	}

	// 5. The response's text and usage are split at the record, and the turn's
	// provider_usage lines sum to every model call.
	var recordedTexts []string
	for _, item := range turns[0].response.Output {
		if message, ok := item.Data.(llm.Message); ok {
			recordedTexts = append(recordedTexts, message.Text)
		}
	}
	if !slices.Equal(recordedTexts, []string{"Cleaning up."}) {
		t.Fatalf("recorded text = %q", recordedTexts)
	}
	if turns[0].response.Usage.InputTokens != 1000 || response.Usage.InputTokens != 1500 {
		t.Fatalf("usage = %+v, %+v", turns[0].response.Usage, response.Usage)
	}
	if turns[0].response.FirstRequestUsage == nil || response.FirstRequestUsage != nil {
		t.Fatalf("first request usage = %+v, %+v", turns[0].response.FirstRequestUsage, response.FirstRequestUsage)
	}
	var lines int
	var input, output int64
	for _, a := range r.activities {
		if a.Kind != "provider_usage" {
			continue
		}
		lines++
		input += a.Usage.InputTokens
		output += a.Usage.OutputTokens
	}
	if lines != 1 || input != 2500 || output != 25 {
		t.Fatalf("%d provider usage lines = %d/%d, want one of 2500/25: %+v", lines, input, output, r.activities)
	}
	if total := turns[0].response.Usage.InputTokens + response.Usage.InputTokens; total != input {
		t.Fatalf("the responses report %d input tokens, the lines %d", total, input)
	}
}

// TestRunsOneOfTwoCallsAndRecordsTheOther fixes a batch of two: the call the
// CLI ran is recorded as stage 2-B records it, the refused one is run by
// Unreal, and the abort waits for both.
func TestRunsOneOfTwoCallsAndRecordsTheOther(t *testing.T) {
	t.Parallel()
	ran := map[string]any{"path": "a.txt"}
	refused := map[string]any{"command": "git push"}
	f := newFakeTurn(t, []map[string]any{
		assistantCalls("m1", "Two things.", callStep("c1", "view", ran), callStep("c2", "bash", refused)),
		toolStart("c1", "view", ran),
		preToolUseIn("c1", "view", ran, ""),
		postToolUse("c1", "view", ran, "file body"),
		toolComplete("c1", true),
		toolStart("c2", "bash", refused),
		preToolUseIn("c2", "bash", refused, ""),
		// The whole batch is done before Unreal cuts it.
		rulesRefusal("c2", "git push"),
		await(methodSessionAbort),
		abortedIdle(),
		nextSend(),
		step(eventMessage, map[string]any{"messageId": "m2", "content": "Done."}),
		step(idle, idling),
	})
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("both")}}, identity()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"git push"}; !slices.Equal(f.host.commands, want) {
		t.Fatalf("Unreal's Bash ran %q, want %q", f.host.commands, want)
	}
	// The CLI's own call keeps its 2-B receipt; Unreal's own is the second
	// record.
	turns := f.host.recordedTurns()
	if len(turns) != 2 {
		t.Fatalf("%d records, want 2: %+v", len(turns), turns)
	}
	if turns[0].receipts[0].callID != "c1" || turns[0].receipts[0].text != "file body" {
		t.Fatalf("the CLI's call = %+v", turns[0].receipts[0])
	}
	if turns[1].receipts[0].callID != "c2" {
		t.Fatalf("Unreal's call = %+v", turns[1].receipts[0])
	}
	// One prompt follows the abort: the second prompt carries Unreal's result.
	if prompts := f.sentPrompts(t); len(prompts) != 2 || !strings.Contains(prompts[1], "git push") {
		t.Fatalf("prompts = %q, want Unreal's result in the second", prompts)
	}
}

// TestRunsTwoRefusedCallsInOneRoundTrip fixes one record and one message for
// the refused calls of a batch.
func TestRunsTwoRefusedCallsInOneRoundTrip(t *testing.T) {
	t.Parallel()
	first := map[string]any{"command": "rm -rf build"}
	second := map[string]any{"command": "rm -rf dist"}
	f := newFakeTurn(t, []map[string]any{
		assistantCalls("m1", "", callStep("c1", "bash", first), callStep("c2", "bash", second)),
		toolStart("c1", "bash", first),
		preToolUseIn("c1", "bash", first, ""),
		rulesRefusal("c1", "rm -rf build"),
		toolStart("c2", "bash", second),
		preToolUseIn("c2", "bash", second, ""),
		rulesRefusal("c2", "rm -rf dist"),
		await(methodSessionAbort),
		abortedIdle(),
		nextSend(),
		step(idle, idling),
	})
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("clean both")}}, identity()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"rm -rf build", "rm -rf dist"}; !slices.Equal(f.host.commands, want) {
		t.Fatalf("Unreal's Bash ran %q, want %q", f.host.commands, want)
	}
	turns := f.host.recordedTurns()
	if len(turns) != 1 || len(turns[0].receipts) != 2 {
		t.Fatalf("records = %+v, want one of two calls", turns)
	}
	var calls int
	for _, item := range turns[0].response.Output {
		if call, ok := item.Data.(llm.ToolCall); ok {
			calls++
			if call.Name != tool.BashName {
				t.Fatalf("recorded call = %+v", call)
			}
		}
	}
	if calls != 2 {
		t.Fatalf("%d calls in the record, want 2", calls)
	}
	if prompts := f.sentPrompts(t); len(prompts) != 2 || strings.Count(prompts[1], "Unreal Agent handled") != 2 {
		t.Fatalf("prompts = %q, want one message naming both commands", prompts)
	}
}

// TestDoesNotRunWhatUnrealRefused fixes the refusals U22 leaves alone: the
// gate's deny, Unreal's rejected permission, and the CLI's permission request.
// Each is recorded as stage 2-B records it, with no abort and no message.
func TestDoesNotRunWhatUnrealRefused(t *testing.T) {
	t.Parallel()
	const gate = "Denied by preToolUse hook: Unreal Agent does not approve this call."
	for _, tc := range []struct {
		name  string
		deny  bool
		steps []map[string]any
	}{
		{name: "the gate's deny", deny: true, steps: []map[string]any{
			assistantCalls("m1", "", callStep("c1", "bash", map[string]any{"command": "rm -rf build"})),
			toolStart("c1", "bash", map[string]any{"command": "rm -rf build"}),
			preToolUseIn("c1", "bash", map[string]any{"command": "rm -rf build"}, ""),
			toolCompleteWithError("c1", gate, map[string]any{"code": "denied", "message": gate}),
		}},
		{name: "Unreal's rejection", steps: []map[string]any{
			assistantCalls("m1", "", callStep("c1", "bash", map[string]any{"command": "rm -rf build"})),
			toolStart("c1", "bash", map[string]any{"command": "rm -rf build"}),
			preToolUseIn("c1", "bash", map[string]any{"command": "rm -rf build"}, ""),
			step(eventPermissionRequested, map[string]any{"requestId": "r1", "permissionRequest": map[string]any{
				"kind": "shell", "toolCallId": "c1", "fullCommandText": "rm -rf build"}}),
			await(methodPermissionAnswer),
			step(eventPermissionCompleted, map[string]any{"requestId": "r1", "toolCallId": "c1", "result": map[string]any{"kind": "denied-interactively-by-user"}}),
			toolCompleteWithError("c1", "The user rejected this tool call.", map[string]any{"code": "denied", "message": "The user rejected this tool call."}),
		}},
		{name: "the CLI's permission hook", steps: []map[string]any{
			assistantCalls("m1", "", callStep("c1", "bash", map[string]any{"command": "rm -rf build"})),
			toolStart("c1", "bash", map[string]any{"command": "rm -rf build"}),
			preToolUseIn("c1", "bash", map[string]any{"command": "rm -rf build"}, ""),
			step(eventPermissionRequested, map[string]any{"requestId": "r1", "resolvedByHook": true, "permissionRequest": map[string]any{
				"kind": "shell", "toolCallId": "c1", "fullCommandText": "rm -rf build"}}),
			// The real CLI names only the request: a request its user's hook
			// decided comes back without a toolCallId
			// (cli/logs/h4-user-hooks-discovery.wire.jsonl line 1012).
			step(eventPermissionCompleted, map[string]any{"requestId": "r1", "result": map[string]any{"kind": "denied-by-permission-request-hook"}}),
			toolCompleteWithError("c1", "Permission denied by a PermissionRequest hook.", map[string]any{"code": "denied", "message": "Permission denied by a PermissionRequest hook."}),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			steps := append(slices.Clone(tc.steps), step(idle, idling))
			f := newFakeTurn(t, steps)
			f.decide = func(context.Context, permissionRequestedData) (bool, string) { return false, gate }
			// Read Only denies the shell command's write in Unreal's gate; the
			// other two are refused by Unreal's own permission answer.
			ctx, _, _ := modeContext(t, permission.ReadOnly)
			if !tc.deny {
				ctx = t.Context()
			}
			if _, err := f.respondWith(t, ctx, llm.Request{Model: selected, Input: []llm.Item{user("clean")}}, identity()); err != nil {
				t.Fatal(err)
			}
			if len(f.host.commands) != 0 {
				t.Fatalf("Unreal's Bash ran %q, want nothing", f.host.commands)
			}
			methods := methodsOf(f.files.calls(t))
			if slices.Contains(methods, methodSessionAbort) || len(f.sentPrompts(t)) != 1 {
				t.Fatalf("the CLI saw %q and %d prompts, want no abort and one prompt", methods, len(f.sentPrompts(t)))
			}
			if receipt := f.receipts(t)[0]; !receipt.failed {
				t.Fatalf("receipt = %+v, want the refusal", receipt)
			}
		})
	}
}

// TestDoesNotRunWhatAUsersHookRefused fixes a call a user's own preToolUse hook
// stopped: the CLI's user hooks run before Unreal's, so Unreal's preToolUse
// never came for it, and Unreal runs nothing it did not decide.
func TestDoesNotRunWhatAUsersHookRefused(t *testing.T) {
	t.Parallel()
	const command = "rm -rf build"
	args := map[string]any{"command": command}
	f := newFakeTurn(t, []map[string]any{
		assistantCalls("m1", "", callStep("c1", "bash", args)),
		toolStart("c1", "bash", args),
		// No preToolUse: the user's hook denied the call before Unreal saw it.
		toolCompleteWithError("c1", "Denied by preToolUse hook: S2-USER-DENY", map[string]any{"code": "denied", "message": "Denied by preToolUse hook: S2-USER-DENY"}),
		step(idle, idling),
	})
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("clean")}}, identity()); err != nil {
		t.Fatal(err)
	}
	if len(f.host.commands) != 0 {
		t.Fatalf("Unreal's Bash ran %q, want nothing", f.host.commands)
	}
	if prompts := f.sentPrompts(t); len(prompts) != 1 {
		t.Fatalf("prompts = %q, want the turn's first only", prompts)
	}
	if receipt := f.receipts(t)[0]; !receipt.failed {
		t.Fatalf("receipt = %+v, want the refusal", receipt)
	}
}

// TestRunsARefusalWhoseWordingIsNew fixes U22's test: the CLI's message is not
// read, so a rule with other wording is still followed (U26).
func TestRunsARefusalWhoseWordingIsNew(t *testing.T) {
	t.Parallel()
	const command = "rm -rf build"
	args := map[string]any{"command": command}
	f := newFakeTurn(t, []map[string]any{
		assistantCalls("m1", "", callStep("c1", "bash", args)),
		toolStart("c1", "bash", args),
		preToolUseIn("c1", "bash", args, ""),
		toolCompleteWithError("c1", "Denied by rules.", map[string]any{"code": "denied", "message": "Denied by rules."}),
		await(methodSessionAbort),
		abortedIdle(),
		nextSend(),
		step(idle, idling),
	})
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("clean")}}, identity()); err != nil {
		t.Fatal(err)
	}
	if want := []string{command}; !slices.Equal(f.host.commands, want) {
		t.Fatalf("Unreal's Bash ran %q, want %q", f.host.commands, want)
	}
}

// TestRendezvousFailureEndsAU22Turn fixes a rendezvous that fails while Unreal
// runs the refused command: Respond returns its error and no message follows.
func TestRendezvousFailureEndsAU22Turn(t *testing.T) {
	t.Parallel()
	const command = "rm -rf build"
	args := map[string]any{"command": command}
	f := newFakeTurn(t, []map[string]any{
		assistantCalls("m1", "", callStep("c1", "bash", args)),
		toolStart("c1", "bash", args),
		preToolUseIn("c1", "bash", args, ""),
		rulesRefusal("c1", command),
		await(methodSessionAbort),
		abortedIdle(),
		nextSend(),
		step(idle, idling),
	})
	opt := identity()
	opt.Tools = func(context.Context, llm.Response) ([]llm.ToolOutcome, error) {
		return nil, errors.New("the Host went away")
	}
	_, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("clean")}}, opt)
	if err == nil || !strings.Contains(err.Error(), "record Copilot CLI tool calls: the Host went away") {
		t.Fatalf("err = %v", err)
	}
	if prompts := f.sentPrompts(t); len(prompts) != 1 {
		t.Fatalf("prompts = %q, want the turn's first only", prompts)
	}
}

// TestU22TurnEndsWhenTheRequestEnds fixes a ctx that ends while Unreal runs the
// refused command: the turn ends as a cancelled turn does, with no message.
func TestU22TurnEndsWhenTheRequestEnds(t *testing.T) {
	t.Parallel()
	const command = "rm -rf build"
	args := map[string]any{"command": command}
	f := newFakeTurn(t, []map[string]any{
		assistantCalls("m1", "", callStep("c1", "bash", args)),
		toolStart("c1", "bash", args),
		preToolUseIn("c1", "bash", args, ""),
		rulesRefusal("c1", command),
		await(methodSessionAbort),
		abortedIdle(),
		nextSend(),
		step(idle, idling),
	})
	f.abortWait = time.Minute
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opt := identity()
	opt.Tools = func(context.Context, llm.Response) ([]llm.ToolOutcome, error) {
		cancel() // the user cancels while Unreal's shell runs it
		return []llm.ToolOutcome{{Result: llm.ToolResult{CallID: "c1", Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: "ok"}}}}}, nil
	}
	if _, err := f.respondWith(t, ctx, llm.Request{Model: selected, Input: []llm.Item{user("clean")}}, opt); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the cancellation", err)
	}
	if prompts := f.sentPrompts(t); len(prompts) != 1 {
		t.Fatalf("prompts = %q, want the turn's first only", prompts)
	}
}

// TestRunsASecondRefusalAfterTheFirst fixes U22 again inside the continuation:
// no limit is put on how often the CLI may refuse.
func TestRunsASecondRefusalAfterTheFirst(t *testing.T) {
	t.Parallel()
	first := map[string]any{"command": "rm -rf build"}
	second := map[string]any{"command": "rm -rf dist"}
	f := newFakeTurn(t, []map[string]any{
		assistantCalls("m1", "", callStep("c1", "bash", first)),
		toolStart("c1", "bash", first),
		preToolUseIn("c1", "bash", first, ""),
		rulesRefusal("c1", "rm -rf build"),
		await(methodSessionAbort),
		abortedIdle(),
		nextSend(),
		assistantCalls("m2", "", callStep("c2", "bash", second)),
		toolStart("c2", "bash", second),
		preToolUseIn("c2", "bash", second, ""),
		rulesRefusal("c2", "rm -rf dist"),
		await(methodSessionAbort),
		abortedIdle(),
		nextSend(),
		step(eventMessage, map[string]any{"messageId": "m3", "content": "Both gone."}),
		step(idle, idling),
	})
	response, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("clean")}}, identity())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"rm -rf build", "rm -rf dist"}; !slices.Equal(f.host.commands, want) {
		t.Fatalf("Unreal's Bash ran %q, want %q", f.host.commands, want)
	}
	prompts := f.sentPrompts(t)
	if len(prompts) != 3 || !strings.Contains(prompts[1], "rm -rf build") || !strings.Contains(prompts[2], "rm -rf dist") {
		t.Fatalf("prompts = %q, want one message per refusal", prompts)
	}
	if len(response.Output) != 1 || response.Output[0].Data.(llm.Message).Text != "Both gone." {
		t.Fatalf("final output = %+v", response.Output)
	}
}

// TestAppendedPromptNamesU22 fixes the guidance the model reads: Unreal runs a
// command the CLI declines and sends back a message that starts with its
// prefix, in ordinary turns and at a window boundary alike.
func TestAppendedPromptNamesU22(t *testing.T) {
	t.Parallel()
	for _, windowed := range []bool{false, true} {
		prompt := appendedPrompt("Full Access", windowed, clihost.SubagentCLI{})
		want := "When the Copilot CLI declines a shell command itself, Unreal Agent handles it as an ordinary Bash request under its permission mode. Its result then arrives as a message that starts with \"Unreal Agent handled\". Treat that as the command's real result and do not run the command again."
		if !strings.Contains(prompt, want) {
			t.Fatalf("windowed %v: appended prompt = %q", windowed, prompt)
		}
	}
}

// TestInDirectoryForAU22Command fixes the command Unreal's shell runs: the
// CLI's directory when it differs from the workspace, the command alone when
// they are the same.
func TestInDirectoryForAU22Command(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		cwd, command, want string
	}{
		{cwd: "/w", command: "ls", want: "ls"},
		{cwd: "", command: "ls", want: "ls"},
		{cwd: "/other", command: "ls", want: "cd '/other' && ls"},
		{cwd: "/it's here", command: "ls", want: `cd '/it'\''s here' && ls`},
	} {
		if got := inDirectory(tc.cwd, "/w", tc.command); got != tc.want {
			t.Fatalf("inDirectory(%q) = %q, want %q", tc.cwd, got, tc.want)
		}
	}
}

// TestRefusedBatchWaitsForTheWholeBatch fixes the boundary itself: an
// unfinished call of the batch keeps Unreal from cutting the CLI, and each
// batch is continued once.
func TestRefusedBatchWaitsForTheWholeBatch(t *testing.T) {
	t.Parallel()
	tr := newTurn(t.Context(), llm.RequestOptions{}, selected, "s", nil, nil, nil)
	defer tr.stop()
	raw := func(value any) []byte {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	tr.handle(sessionEvent{Type: eventMessage, Data: raw(map[string]any{"messageId": "m1",
		"toolRequests": []any{map[string]any{"toolCallId": "c1", "name": "bash"}, map[string]any{"toolCallId": "c2", "name": "bash"}}})})
	tr.handle(sessionEvent{Type: eventToolStart, Data: raw(map[string]any{"toolCallId": "c1", "toolName": "bash", "arguments": map[string]any{"command": "rm -rf build"}})})
	tr.tools["c1"].shellHook = true // its preToolUse reached Unreal
	tr.handle(sessionEvent{Type: eventToolComplete, Data: raw(map[string]any{"toolCallId": "c1", "success": false, "error": map[string]any{"code": "denied", "message": "denied"}})})
	if refused, finished := tr.refusedBatch(); refused != nil || finished {
		t.Fatalf("refused = %+v finished = %v while c2 is still running", refused, finished)
	}
	tr.handle(sessionEvent{Type: eventToolStart, Data: raw(map[string]any{"toolCallId": "c2", "toolName": "view", "arguments": map[string]any{"path": "a.txt"}})})
	tr.handle(sessionEvent{Type: eventToolComplete, Data: raw(map[string]any{"toolCallId": "c2", "success": true})})
	refused, finished := tr.refusedBatch()
	if len(refused) != 1 || refused[0].id != "c1" || !finished {
		t.Fatalf("refused = %+v finished = %v, want the finished batch's c1", refused, finished)
	}
	if again, _ := tr.refusedBatch(); again != nil {
		t.Fatalf("the batch was taken again: %+v", again)
	}
}

// TestRefusedBatchIsDoneOnlyWhenEveryCallIs fixes the batch a window boundary
// waits for: a batch is finished once every call of it is, and calls no
// assistant.message named are done once all the calls read so far are.
func TestRefusedBatchIsDoneOnlyWhenEveryCallIs(t *testing.T) {
	t.Parallel()
	tr := newTurn(t.Context(), llm.RequestOptions{}, selected, "s", nil, nil, nil)
	defer tr.stop()
	raw := func(value any) []byte {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	tr.handle(sessionEvent{Type: eventToolStart, Data: raw(map[string]any{"toolCallId": "c1", "toolName": "view", "arguments": map[string]any{"path": "a.txt"}})})
	if _, finished := tr.refusedBatch(); finished {
		t.Fatal("a call nobody reported finished is finished")
	}
	tr.handle(sessionEvent{Type: eventToolComplete, Data: raw(map[string]any{"toolCallId": "c1", "success": true})})
	if refused, finished := tr.refusedBatch(); len(refused) != 0 || !finished {
		t.Fatalf("refused = %+v finished = %v, want a finished batch with nothing to run", refused, finished)
	}
}

// TestBatchesAreConsumedOneAtATime fixes the two batches of one turn: the
// first one is taken before the second is looked at.
func TestBatchesAreConsumedOneAtATime(t *testing.T) {
	t.Parallel()
	tr := newTurn(t.Context(), llm.RequestOptions{}, selected, "s", nil, nil, nil)
	defer tr.stop()
	raw := func(value any) []byte {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	tr.handle(sessionEvent{Type: eventMessage, Data: raw(map[string]any{"messageId": "m1",
		"toolRequests": []any{map[string]any{"toolCallId": "c1", "name": "bash"}}})})
	tr.handle(sessionEvent{Type: eventMessage, Data: raw(map[string]any{"messageId": "m2",
		"toolRequests": []any{map[string]any{"toolCallId": "c2", "name": "bash"}}})})
	for _, call := range []string{"c1", "c2"} {
		tr.handle(sessionEvent{Type: eventToolStart, Data: raw(map[string]any{"toolCallId": call, "toolName": "bash", "arguments": map[string]any{"command": "rm -rf " + call}})})
		tr.tools[call].shellHook = true
		tr.handle(sessionEvent{Type: eventToolComplete, Data: raw(map[string]any{"toolCallId": call, "success": false, "error": map[string]any{"code": "denied", "message": "denied"}})})
	}
	if refused, finished := tr.refusedBatch(); len(refused) != 1 || refused[0].id != "c1" || !finished {
		t.Fatalf("first batch = %+v finished = %v, want c1", refused, finished)
	}
	if refused, _ := tr.refusedBatch(); len(refused) != 1 || refused[0].id != "c2" {
		t.Fatalf("second batch = %+v, want c2", refused)
	}
	if refused, _ := tr.refusedBatch(); refused != nil {
		t.Fatalf("nothing left, got %+v", refused)
	}
}

// TestRefusedCallWithoutABatchIsStillRun fixes a refusal no assistant.message
// named: it is not dropped, and it is not run twice.
func TestRefusedCallWithoutABatchIsStillRun(t *testing.T) {
	t.Parallel()
	tr := newTurn(t.Context(), llm.RequestOptions{}, selected, "s", nil, nil, nil)
	defer tr.stop()
	raw := func(value any) []byte {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	tr.handle(sessionEvent{Type: eventToolStart, Data: raw(map[string]any{"toolCallId": "c1", "toolName": "bash", "arguments": map[string]any{"command": "rm -rf build"}})})
	tr.tools["c1"].shellHook = true
	tr.handle(sessionEvent{Type: eventToolComplete, Data: raw(map[string]any{"toolCallId": "c1", "success": false, "error": map[string]any{"code": "denied", "message": "denied"}})})
	refused, finished := tr.refusedBatch()
	if len(refused) != 1 || refused[0].id != "c1" || !finished {
		t.Fatalf("refused = %+v finished = %v, want c1", refused, finished)
	}
	if again, _ := tr.refusedBatch(); again != nil {
		t.Fatalf("the call was taken again: %+v", again)
	}
}

// A workspace read the gate answered with view, grep and glob (2-1) is
// Unreal's own refusal, so U22 leaves it alone: Unreal's Bash runs nothing and
// the CLI keeps its one refusal in the conversation.
func TestDoesNotRunAWorkspaceReadItAnswered(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	command := "cat a.go"
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("text\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"command": command}
	f := newFakeTurnConfig(t, []map[string]any{
		assistantCalls("m1", "", callStep("c1", "bash", args)),
		toolStart("c1", "bash", args),
		preToolUseIn("c1", "bash", args, dir),
		toolCompleteWithError("c1", "Denied by preToolUse hook: "+command, map[string]any{"code": "denied", "message": "Denied by preToolUse hook: " + command}),
		step(idle, idling),
	}, func(config *Config) { config.Directory = dir })
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("read")}}, identity()); err != nil {
		t.Fatal(err)
	}
	if len(f.host.commands) != 0 {
		t.Fatalf("Unreal's Bash ran %q, want nothing", f.host.commands)
	}
	methods := methodsOf(f.files.calls(t))
	if slices.Contains(methods, methodSessionAbort) || len(f.sentPrompts(t)) != 1 {
		t.Fatalf("the CLI saw %q and %d prompts, want no abort and one prompt", methods, len(f.sentPrompts(t)))
	}
	if receipt := f.receipts(t)[0]; !receipt.failed {
		t.Fatalf("receipt = %+v, want the refusal", receipt)
	}
}
