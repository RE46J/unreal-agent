package copilotagent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/clihost"
)

// Stage 2-C: the input that arrives while a turn runs reaches the model after
// a tool call, as claudeagent's batch passes it (the CLI has no PostToolBatch),
// and a batch the Host answers with RotateWindow ends the turn at
// llm.StopWindowBoundary without sending anything more into the conversation
// that is ending (cli/NOTES-cli-checks.md §9 and §10).

// hookAnswers are the answers the CLI received to one hook type, in order.
func (f fakeTurn) hookAnswers(t *testing.T, hookType string) []hookAnswer {
	t.Helper()
	var answers []hookAnswer
	for _, line := range f.files.readLog(t) {
		_, body, ok := strings.Cut(line, "hook "+hookType+" ")
		if !ok || !strings.HasPrefix(body, "{") {
			continue
		}
		var answer hookAnswer
		if err := json.Unmarshal(jsontext.Value(body), &answer); err != nil {
			t.Fatalf("hook answer %s: %v", body, err)
		}
		answers = append(answers, answer)
	}
	return answers
}

// additionalContext is the text a post hook's answer adds to the tool result.
func additionalContext(t *testing.T, answer hookAnswer) string {
	t.Helper()
	if answer.Output == nil {
		return ""
	}
	data, err := json.Marshal(answer.Output)
	if err != nil {
		t.Fatal(err)
	}
	var output postToolUseOutput
	if err := json.Unmarshal(data, &output); err != nil {
		t.Fatalf("hook output %s: %v", data, err)
	}
	return output.AdditionalContext
}

// nthLine is where the nth (1-based) logged line that starts with prefix was,
// or -1. The fake logs a hook's answer, not its input, so a hook is found by
// its kind and its order.
func (f fakeTurn) nthLine(t *testing.T, prefix string, n int) int {
	t.Helper()
	for i, line := range f.files.readLog(t) {
		if strings.HasPrefix(line, prefix) {
			n--
			if n == 0 {
				return i
			}
		}
	}
	return -1
}

// userWhileWorking is the sentence a user's input becomes, as claudeagent
// writes it.
func userWhileWorking(text string) string {
	return `The user wrote while you were working: "` + text + `". Answer the user first, then continue if still appropriate.`
}

// TestPostToolUseCarriesTheInputThatArrived fixes the delivery: the answer to
// a call's postToolUse carries the queued input in additionalContext, after
// the call was recorded (claudeagent's order).
func TestPostToolUseCarriesTheInputThatArrived(t *testing.T) {
	t.Parallel()
	const peer = "子からの連絡"
	args := map[string]any{"path": "a.txt"}
	f := newFakeTurn(t, []map[string]any{
		assistantCalls("m1", "", callStep("c1", "view", args)),
		toolStart("c1", "view", args),
		preToolUseIn("c1", "view", args, ""),
		postToolUse("c1", "view", args, "a body"),
		toolComplete("c1", true),
		step(idle, idling),
	})
	recordsAtSteering := -1
	opt := identity()
	opt.Steering = func(context.Context) ([]llm.BatchInput, error) {
		recordsAtSteering = len(f.host.recordedTurns())
		return []llm.BatchInput{{Text: "review first"}, {Text: peer, Peer: true}}, nil
	}
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("read a.txt")}}, opt); err != nil {
		t.Fatal(err)
	}
	if recordsAtSteering != 1 {
		t.Fatalf("%d records at Steering, want the call recorded first", recordsAtSteering)
	}
	answers := f.hookAnswers(t, hookPostToolUse)
	if len(answers) != 1 {
		t.Fatalf("%d postToolUse answers, want 1", len(answers))
	}
	if got, want := additionalContext(t, answers[0]), userWhileWorking("review first")+"\n\n"+peer; got != want {
		t.Fatalf("additionalContext = %q, want %q", got, want)
	}
	// The receipt is the tool's own result: the input goes into the answer,
	// not into what the Host records.
	if receipt := f.receipts(t)[0]; receipt.text != "a body" || receipt.failed {
		t.Fatalf("receipt = %+v", receipt)
	}
}

// TestPostToolUseWithoutInputAnswersNothing fixes the answer without queued
// input: no output at all, so the CLI adds nothing to the tool's result.
func TestPostToolUseWithoutInputAnswersNothing(t *testing.T) {
	t.Parallel()
	args := map[string]any{"path": "a.txt"}
	steps := []map[string]any{
		toolStart("c1", "view", args),
		preToolUseIn("c1", "view", args, ""),
		postToolUse("c1", "view", args, "a body"),
		toolComplete("c1", true),
		step(idle, idling),
	}
	for _, tc := range []struct {
		name string
		opt  func(opt *llm.RequestOptions)
	}{
		{name: "no steering at all"},
		{name: "steering with nothing queued", opt: func(opt *llm.RequestOptions) {
			opt.Steering = func(context.Context) ([]llm.BatchInput, error) { return nil, nil }
		}},
		{name: "a batch with nothing queued", opt: func(opt *llm.RequestOptions) {
			opt.AfterToolBatch = func(context.Context, int64) (llm.ToolBatchContinuation, error) {
				return llm.ToolBatchContinuation{}, nil
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeTurn(t, slices.Clone(steps))
			opt := identity()
			if tc.opt != nil {
				tc.opt(&opt)
			}
			if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("read a.txt")}}, opt); err != nil {
				t.Fatal(err)
			}
			answer := f.hookAnswers(t, hookPostToolUse)[0]
			if answer.Output != nil {
				t.Fatalf("hook answer = %+v, want no output", answer)
			}
		})
	}
}

// TestAfterToolBatchGetsTheLastCallsInputTokens fixes the window-aware path:
// the input token count is the latest assistant.usage's input tokens, so the
// Host can rotate before the CLI's conversation outgrows the model's window.
func TestAfterToolBatchGetsTheLastCallsInputTokens(t *testing.T) {
	t.Parallel()
	args := map[string]any{"path": "a.txt"}
	f := newFakeTurn(t, []map[string]any{
		step(eventUsage, usage("mai-code-2-flash", 1000, 0, 10, 0, 100, 1e9)),
		toolStart("c1", "view", args),
		preToolUseIn("c1", "view", args, ""),
		step(eventUsage, usage("mai-code-2-flash", 2000, 0, 20, 0, 200, 2e9)),
		postToolUse("c1", "view", args, "a body"),
		toolComplete("c1", true),
		step(idle, idling),
	})
	var got []int64
	opt := identity()
	opt.Steering = func(context.Context) ([]llm.BatchInput, error) {
		t.Error("Steering was called with a window")
		return nil, nil
	}
	opt.AfterToolBatch = func(_ context.Context, inputTokens int64) (llm.ToolBatchContinuation, error) {
		got = append(got, inputTokens)
		return llm.ToolBatchContinuation{}, nil
	}
	window := &llm.ConversationWindow{Boundary: "w1", DeliveredItems: 1}
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("read a.txt")}, Window: window}, opt); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []int64{2000}) {
		t.Fatalf("AfterToolBatch got %v, want the latest call's 2000", got)
	}
}

// TestWithoutAWindowInputGoesThroughSteering fixes the other half: a turn
// without a window cannot rotate, so run clears AfterToolBatch and the input
// goes through Steering even when the caller offers both.
func TestWithoutAWindowInputGoesThroughSteering(t *testing.T) {
	t.Parallel()
	args := map[string]any{"path": "a.txt"}
	f := newFakeTurn(t, []map[string]any{
		toolStart("c1", "view", args),
		preToolUseIn("c1", "view", args, ""),
		postToolUse("c1", "view", args, "a body"),
		toolComplete("c1", true),
		step(idle, idling),
	})
	var steering int
	opt := identity()
	opt.Steering = func(context.Context) ([]llm.BatchInput, error) {
		steering++
		return []llm.BatchInput{{Text: "keep going"}}, nil
	}
	opt.AfterToolBatch = func(context.Context, int64) (llm.ToolBatchContinuation, error) {
		t.Error("AfterToolBatch was called without a window")
		return llm.ToolBatchContinuation{}, nil
	}
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("read a.txt")}}, opt); err != nil {
		t.Fatal(err)
	}
	if steering != 1 {
		t.Fatalf("Steering was called %d times, want 1", steering)
	}
}

// TestPostToolUseFailureAsksForNoInput fixes the hook stage 2-C leaves out: a
// failed call's additionalContext becomes another user message, and whether
// that stays after a resume is unchecked, so no input goes with it and the
// Host keeps the input for the next postToolUse or the next turn.
func TestPostToolUseFailureAsksForNoInput(t *testing.T) {
	t.Parallel()
	args := map[string]any{"path": "a.txt"}
	f := newFakeTurn(t, []map[string]any{
		toolStart("c1", "view", args),
		preToolUseIn("c1", "view", args, ""),
		postToolUseFailure("c1", "view", args, "Path does not exist"),
		toolCompleteWithError("c1", "Path does not exist", map[string]any{"code": "failure", "message": "Path does not exist"}),
		step(idle, idling),
	})
	opt := identity()
	opt.Steering = func(context.Context) ([]llm.BatchInput, error) {
		t.Error("Steering was called for a postToolUseFailure")
		return []llm.BatchInput{{Text: "keep going"}}, nil
	}
	opt.AfterToolBatch = func(context.Context, int64) (llm.ToolBatchContinuation, error) {
		t.Error("AfterToolBatch was called for a postToolUseFailure")
		return llm.ToolBatchContinuation{}, nil
	}
	window := &llm.ConversationWindow{Boundary: "w1", DeliveredItems: 1}
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("read a.txt")}, Window: window}, opt); err != nil {
		t.Fatal(err)
	}
	answer := f.hookAnswers(t, hookPostToolUseFailure)[0]
	if answer.Output != nil {
		t.Fatalf("hook answer = %+v, want no output", answer)
	}
}

// TestRotateWindowStopsAfterTheWholeBatch fixes the window switch: the abort
// waits for every call of the batch, nothing more reaches the conversation,
// and the turn ends at the window boundary instead of failing.
func TestRotateWindowStopsAfterTheWholeBatch(t *testing.T) {
	t.Parallel()
	first := map[string]any{"path": "a.txt"}
	second := map[string]any{"path": "b.txt"}
	f := newFakeTurn(t, []map[string]any{
		assistantCalls("m1", "Two files.", callStep("c1", "view", first), callStep("c2", "view", second)),
		step(eventUsage, usage("mai-code-2-flash", 900_000, 0, 10, 0, 100, 1e9)),
		toolStart("c1", "view", first),
		preToolUseIn("c1", "view", first, ""),
		postToolUse("c1", "view", first, "a body"),
		toolStart("c2", "view", second),
		preToolUseIn("c2", "view", second, ""),
		postToolUse("c2", "view", second, "b body"),
		toolComplete("c1", true),
		toolComplete("c2", true),
		await(methodSessionAbort),
		abortedIdle(),
	})
	var steering int
	var r recorder
	opt := r.options(identity())
	opt.AfterToolBatch = func(context.Context, int64) (llm.ToolBatchContinuation, error) {
		steering++
		return llm.ToolBatchContinuation{RotateWindow: true}, nil
	}
	window := &llm.ConversationWindow{Boundary: "w1", DeliveredItems: 1}
	response, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("read both")}, Window: window}, opt)
	if err != nil {
		t.Fatalf("err = %v, want the window boundary", err)
	}
	if response.Stop != llm.StopWindowBoundary || len(response.Output) != 0 {
		t.Fatalf("response = %+v, want an empty window boundary", response)
	}
	// The switch stops the turn there: the second call's post hook asked for
	// nothing, and no message followed the abort.
	if steering != 1 {
		t.Fatalf("AfterToolBatch was called %d times, want the first call's only", steering)
	}
	if sends := len(f.sentPrompts(t)); sends != 1 {
		t.Fatalf("%d prompts, want the turn's first only: %q", sends, f.sentPrompts(t))
	}
	// The abort waited for the whole batch: the CLI answered both calls' post
	// hooks before it was cut (cli/NOTES-cli-checks.md §10).
	secondHook, abort := f.nthLine(t, "hook "+hookPostToolUse+" ", 2), f.nthLine(t, methodSessionAbort+" ", 1)
	if secondHook < 0 || abort < 0 || secondHook > abort {
		t.Fatalf("the CLI saw %q, want both post hooks before the abort", f.files.readLog(t))
	}
	// The turn's one usage line still reports what its model calls spent.
	var lines int
	for _, a := range r.activities {
		if a.Kind == "provider_usage" {
			lines++
		}
	}
	if lines != 1 {
		t.Fatalf("%d provider usage lines, want 1: %+v", lines, r.activities)
	}
}

// TestRotateWindowWithARefusedCallRunsItWithoutSending fixes one batch that
// both needs U22 and ends the window: Unreal's Bash runs and records the
// command (the new window is built from Unreal's history), and the
// conversation gets no message at all.
func TestRotateWindowWithARefusedCallRunsItWithoutSending(t *testing.T) {
	t.Parallel()
	const command = "rm -rf build"
	shell := map[string]any{"command": command}
	view := map[string]any{"path": "a.txt"}
	f := newFakeTurn(t, []map[string]any{
		assistantCalls("m1", "", callStep("c1", "bash", shell), callStep("c2", "view", view)),
		toolStart("c1", "bash", shell),
		preToolUseIn("c1", "bash", shell, "/elsewhere/w"),
		toolStart("c2", "view", view),
		preToolUseIn("c2", "view", view, ""),
		postToolUse("c2", "view", view, "a body"),
		rulesRefusal("c1", command),
		toolComplete("c2", true),
		await(methodSessionAbort),
		abortedIdle(),
	})
	opt := identity()
	opt.AfterToolBatch = func(context.Context, int64) (llm.ToolBatchContinuation, error) {
		return llm.ToolBatchContinuation{RotateWindow: true}, nil
	}
	window := &llm.ConversationWindow{Boundary: "w1", DeliveredItems: 1}
	response, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("clean and read")}, Window: window}, opt)
	if err != nil {
		t.Fatalf("err = %v, want the window boundary", err)
	}
	if response.Stop != llm.StopWindowBoundary || len(response.Output) != 0 {
		t.Fatalf("response = %+v, want an empty window boundary", response)
	}
	if want := []string{"cd '/elsewhere/w' && " + command}; !slices.Equal(f.host.commands, want) {
		t.Fatalf("Unreal's Bash ran %q, want %q", f.host.commands, want)
	}
	var ran bool
	for _, turn := range f.host.recordedTurns() {
		for _, receipt := range turn.receipts {
			if receipt.callID == "c1" {
				ran = true
			}
		}
	}
	if !ran {
		t.Fatalf("records = %+v, want Unreal's own run of c1", f.host.recordedTurns())
	}
	if sends := len(f.sentPrompts(t)); sends != 1 {
		t.Fatalf("%d prompts, want the turn's first only: %q", sends, f.sentPrompts(t))
	}
}

// TestU22ContinuationCarriesTheInput fixes the input after a hand-off: the
// message that continues the conversation carries Unreal's result and, after
// it, the queued input.
func TestU22ContinuationCarriesTheInput(t *testing.T) {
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
	opt.Steering = func(context.Context) ([]llm.BatchInput, error) {
		return []llm.BatchInput{{Text: "review first"}, {Text: "子からの連絡", Peer: true}}, nil
	}
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("clean")}}, opt); err != nil {
		t.Fatal(err)
	}
	prompts := f.sentPrompts(t)
	if len(prompts) != 2 {
		t.Fatalf("%d prompts, want the hand-off's message too: %q", len(prompts), prompts)
	}
	handed := "Unreal Agent handled `" + command + "` in its own shell, because the Copilot CLI refused it. Unreal Agent's result (approval and execution):\nok"
	if want := handed + "\n\n" + userWhileWorking("review first") + "\n\n子からの連絡"; prompts[1] != want {
		t.Fatalf("the hand-off message = %q, want %q", prompts[1], want)
	}
}

// TestU22ContinuationStopsAtAWindowBoundary fixes a switch the Host asks for
// after a hand-off: the conversation gets no message at all, and the turn ends
// at the window boundary with Unreal's run already recorded.
func TestU22ContinuationStopsAtAWindowBoundary(t *testing.T) {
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
	})
	opt := identity()
	opt.AfterToolBatch = func(context.Context, int64) (llm.ToolBatchContinuation, error) {
		return llm.ToolBatchContinuation{RotateWindow: true}, nil
	}
	window := &llm.ConversationWindow{Boundary: "w1", DeliveredItems: 1}
	response, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("clean")}, Window: window}, opt)
	if err != nil {
		t.Fatalf("err = %v, want the window boundary", err)
	}
	if response.Stop != llm.StopWindowBoundary || len(response.Output) != 0 {
		t.Fatalf("response = %+v, want an empty window boundary", response)
	}
	if want := []string{command}; !slices.Equal(f.host.commands, want) {
		t.Fatalf("Unreal's Bash ran %q, want %q", f.host.commands, want)
	}
	if sends := len(f.sentPrompts(t)); sends != 1 {
		t.Fatalf("%d prompts, want the turn's first only: %q", sends, f.sentPrompts(t))
	}
}

// TestSteeringFailureEndsTheTurn fixes a failing Steering or AfterToolBatch:
// the turn ends with that error, and the hook's answer adds nothing.
func TestSteeringFailureEndsTheTurn(t *testing.T) {
	t.Parallel()
	args := map[string]any{"path": "a.txt"}
	steps := []map[string]any{
		assistantCalls("m1", "", callStep("c1", "view", args)),
		toolStart("c1", "view", args),
		preToolUseIn("c1", "view", args, ""),
		postToolUse("c1", "view", args, "a body"),
		toolComplete("c1", true),
		step(idle, idling),
	}
	for _, tc := range []struct {
		name   string
		window bool
		opt    func(*llm.RequestOptions)
	}{
		{name: "Steering", opt: func(opt *llm.RequestOptions) {
			opt.Steering = func(context.Context) ([]llm.BatchInput, error) { return nil, errors.New("the Host went away") }
		}},
		{name: "AfterToolBatch", window: true, opt: func(opt *llm.RequestOptions) {
			opt.AfterToolBatch = func(context.Context, int64) (llm.ToolBatchContinuation, error) {
				return llm.ToolBatchContinuation{}, errors.New("the Host went away")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeTurn(t, slices.Clone(steps))
			opt := identity()
			tc.opt(&opt)
			request := llm.Request{Model: selected, Input: []llm.Item{user("read a.txt")}}
			if tc.window {
				request.Window = &llm.ConversationWindow{Boundary: "w1", DeliveredItems: 1}
			}
			if _, err := f.respond(t, request, opt); err == nil || !strings.Contains(err.Error(), "the Host went away") {
				t.Fatalf("err = %v, want the Host's error", err)
			}
			if answer := f.hookAnswers(t, hookPostToolUse)[0]; answer.Output != nil {
				t.Fatalf("hook answer = %+v, want no output", answer)
			}
		})
	}
}

// TestTheCLIsEnvironmentNamesThisSession fixes the environment the CLI's shell
// needs: this turn's Host socket and Session, once each, in place of the
// parent's own values.
func TestTheCLIsEnvironmentNamesThisSession(t *testing.T) {
	t.Parallel()
	f := newFakeTurnConfig(t, []map[string]any{step(eventMessage, map[string]any{"messageId": "m1", "content": "One."}), step(idle, idling)},
		func(config *Config) { config.Subagents = clihostSubagents("/opt/unreal/unreal-agent") },
		subagentSocketEnv+"=/parent/host.sock", subagentSessionEnv+"=parent-session")
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, identity()); err != nil {
		t.Fatal(err)
	}
	record := f.files.readRecord(t)
	for name, want := range map[string]string{subagentSocketEnv: "/run/host.sock", subagentSessionEnv: "session-1"} {
		if record.EnvValues[name] != want {
			t.Fatalf("%s = %q in the CLI's environment, want %q", name, record.EnvValues[name], want)
		}
	}
}

// TestTheCLIWithoutASessionGetsNoHostVariables fixes a turn without a Session:
// it has no children, so the CLI gets no Host socket and no Session, and the
// parent's own values are not passed through either.
func TestTheCLIWithoutASessionGetsNoHostVariables(t *testing.T) {
	t.Parallel()
	f := newFakeTurnConfig(t, []map[string]any{step(eventMessage, map[string]any{"messageId": "m1", "content": "One."}), step(idle, idling)},
		func(config *Config) { config.Subagents = clihostSubagents("/opt/unreal/unreal-agent") },
		subagentSocketEnv+"=/parent/host.sock", subagentSessionEnv+"=parent-session")
	opt := llm.RequestOptions{Identity: llm.RequestIdentity{TurnID: "turn-1"}}
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, opt); err != nil {
		t.Fatal(err)
	}
	record := f.files.readRecord(t)
	for _, name := range []string{subagentSocketEnv, subagentSessionEnv} {
		if got, ok := record.EnvValues[name]; ok {
			t.Fatalf("%s = %q in the CLI's environment, want none", name, got)
		}
	}
}

// systemOf is the appended system prompt of one session.create or resume.
func systemOf(t *testing.T, call fakeCall) string {
	t.Helper()
	var options sessionOptions
	if err := json.Unmarshal(call.params, &options); err != nil {
		t.Fatal(err)
	}
	if options.SystemMessage == nil || options.SystemMessage.Mode != "append" {
		t.Fatalf("%s systemMessage = %+v", call.method, options.SystemMessage)
	}
	return options.SystemMessage.Content
}

// TestTheSystemPromptNamesThisTurnsRoles fixes the delegation guidance and its
// per-turn resolution: the roles are read for every turn, so the resume of a
// later turn carries the roles selected now.
func TestTheSystemPromptNamesThisTurnsRoles(t *testing.T) {
	t.Parallel()
	turns := 0
	f := newFakeTurnConfig(t, []map[string]any{step(eventMessage, map[string]any{"messageId": "m1", "content": "One."}), step(idle, idling)},
		func(config *Config) {
			config.Subagents = clihost.SubagentCLI{
				Binary: "/opt/unreal/unreal-agent", SettingsCommand: "/opt/unreal/unreal-agent",
				ContextCommand: "/opt/unreal/unreal-agent", Socket: "/run/host.sock",
				Roles: func(context.Context) []clihost.SubagentRole {
					turns++
					model := "gpt-6.2-sol"
					if turns > 1 {
						model = "gpt-6.3-sol"
					}
					return []clihost.SubagentRole{{Role: "lead", Provider: "openai-codex", Model: model, Templates: []string{"lead"}, Available: true}}
				},
			}
		})
	first, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("first")}}, identity())
	if err != nil {
		t.Fatal(err)
	}
	f.setSteps(t, []map[string]any{step(eventMessage, map[string]any{"messageId": "m2", "content": "Two."}), step(idle, idling)})
	if _, err := f.respond(t, llm.Request{Model: selected, Input: append(append([]llm.Item{user("first")}, first.Output...), user("second"))}, identity()); err != nil {
		t.Fatal(err)
	}
	calls := f.files.calls(t)
	opened := append(callsTo(calls, methodSessionCreate), callsTo(calls, methodSessionResume)...)
	if len(opened) != 2 {
		t.Fatalf("the CLI saw %q", methodsOf(calls))
	}
	create, resume := systemOf(t, opened[0]), systemOf(t, opened[1])
	const flags = "--check-command TEXT --check-paths GLOBS"
	if !strings.Contains(create, flags) || !strings.Contains(resume, flags) {
		t.Errorf("expected machine check flags on both create and resume")
	}
	if !strings.Contains(create, "gpt-6.2-sol") || !strings.Contains(create, "subagent start") {
		t.Fatalf("create systemMessage = %q, want the first turn's roles", create)
	}
	if !strings.Contains(resume, "gpt-6.3-sol") || strings.Contains(resume, "gpt-6.2-sol") {
		t.Fatalf("resume systemMessage = %q, want the roles read for this turn", resume)
	}
}

// TestTheSystemPromptWithoutASessionHasNoChildren fixes a turn without a
// Session: it has no children, so the prompt carries none of the Host's
// commands and only clihost's one line for a Session whose roles are
// unavailable, as claudeagent's prompt does without a Session.
func TestTheSystemPromptWithoutASessionHasNoChildren(t *testing.T) {
	t.Parallel()
	const cli = "/opt/unreal/unreal-agent"
	f := newFakeTurnConfig(t, []map[string]any{step(eventMessage, map[string]any{"messageId": "m1", "content": "One."}), step(idle, idling)},
		func(config *Config) { config.Subagents = clihostSubagents(cli) })
	opt := llm.RequestOptions{Identity: llm.RequestIdentity{TurnID: "turn-1"}}
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, opt); err != nil {
		t.Fatal(err)
	}
	system := systemOf(t, callsTo(f.files.calls(t), methodSessionCreate)[0])
	if !strings.Contains(system, "【要確認】") {
		t.Fatalf("systemMessage = %q, want Unreal's own lines", system)
	}
	if strings.Contains(system, cli) || strings.Contains(system, "Templates:") || strings.Contains(system, "state show") {
		t.Fatalf("systemMessage = %q, want no Host commands without a Session", system)
	}
	if got := strings.Count(system, "delegation"); got != 1 {
		t.Fatalf("systemMessage names delegation %d times, want clihost's one line: %q", got, system)
	}
}

// TestAppendedPromptKeepsU22AndWindowNotes fixes what the appended prompt
// keeps besides the guidance.
func TestAppendedPromptKeepsU22AndWindowNotes(t *testing.T) {
	t.Parallel()
	prompt := appendedPrompt("Full Access", true, clihost.SubagentCLI{})
	for _, want := range []string{"【要確認】", ranPrefix, windowNote} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("appended prompt lacks %q: %s", want, prompt)
		}
	}
	if strings.Contains(prompt, "ask_user") || strings.Contains(prompt, "AskUserQuestion") {
		t.Fatalf("appended prompt names an ask-user tool the CLI does not have: %s", prompt)
	}
}

// TestRotateWindowWithoutAnAbortAnswerIsAnError fixes the case 2-C does not
// turn into a window boundary: a CLI that does not stop after session.abort
// ends the turn with an error.
func TestRotateWindowWithoutAnAbortAnswerIsAnError(t *testing.T) {
	t.Parallel()
	args := map[string]any{"path": "a.txt"}
	f := newFakeTurn(t, []map[string]any{
		assistantCalls("m1", "", callStep("c1", "view", args)),
		toolStart("c1", "view", args),
		preToolUseIn("c1", "view", args, ""),
		postToolUse("c1", "view", args, "a body"),
		toolComplete("c1", true),
		// The abort is answered, and the CLI never sends an idle.
		await(methodSessionAbort),
	})
	f.abortWait = 20 * time.Millisecond
	opt := identity()
	opt.AfterToolBatch = func(context.Context, int64) (llm.ToolBatchContinuation, error) {
		return llm.ToolBatchContinuation{RotateWindow: true}, nil
	}
	window := &llm.ConversationWindow{Boundary: "w1", DeliveredItems: 1}
	_, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("read a.txt")}, Window: window}, opt)
	if err == nil || !strings.Contains(err.Error(), "session.abort") {
		t.Fatalf("err = %v, want the failed abort", err)
	}
}
