package copilotagent

import (
	"context"
	"encoding/json/v2"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/clihost"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/tool/observed"
)

// The CLI's order for one tool call (cli/NOTES-cli-checks.md §1, 2026-12-07):
// tool.execution_start, preToolUse, the permission, postToolUse (or
// postToolUseFailure), tool.execution_complete. Stage 2-B records the call
// between the post hook and tool.execution_complete, as claudeagent records
// Claude Code's batch.
func toolStart(call, name string, arguments map[string]any) map[string]any {
	return step(eventToolStart, map[string]any{"toolCallId": call, "toolName": name, "arguments": arguments})
}

func toolComplete(call string, success bool) map[string]any {
	return step(eventToolComplete, map[string]any{"toolCallId": call, "success": success})
}

func toolCompleteWithError(call, message string, data map[string]any) map[string]any {
	return step(eventToolComplete, map[string]any{"toolCallId": call, "success": false, "error": data})
}

// postToolUse is the hook of a call that ran, as the CLI sends it after the
// tool returned.
func postToolUse(call, name string, arguments map[string]any, result string) map[string]any {
	return hook(hookPostToolUse, map[string]any{"toolCallId": call, "toolName": name, "toolArgs": arguments,
		"toolResult": map[string]any{"textResultForLlm": result, "resultType": "success"}})
}

// postToolUseFailure is the hook of a call that failed, as the CLI sends it.
func postToolUseFailure(call, name string, arguments map[string]any, message string) map[string]any {
	return hook(hookPostToolUseFailure, map[string]any{"toolCallId": call, "toolName": name, "toolArgs": arguments, "error": message})
}

// preToolUse is the hook the CLI asks Unreal before a tool runs.
func preToolUse(call, name string, arguments map[string]any) map[string]any {
	return hook(hookPreToolUse, map[string]any{"toolCallId": call, "toolName": name, "toolArgs": arguments})
}

// receipts are the receipts of the single record a turn sent, checked.
func (f fakeTurn) receipts(t *testing.T) []recordedReceipt {
	t.Helper()
	turns := f.host.recordedTurns()
	if len(turns) != 1 {
		t.Fatalf("%d records, want 1: %+v", len(turns), turns)
	}
	return turns[0].receipts
}

// TestRecordsEachToolCallAsItsOwnResponse fixes one call: the text before it
// and the calls' usage go with its record, the text after it with the final
// response.
func TestRecordsEachToolCallAsItsOwnResponse(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventMessage, map[string]any{"messageId": "m1", "content": "Let me look."}),
		step(eventUsage, usage("mai-code-2-flash", 1000, 0, 10, 0, 100, 1e9)),
		toolStart("c1", "view", map[string]any{"path": "a.txt"}),
		preToolUse("c1", "view", map[string]any{"path": "a.txt"}),
		postToolUse("c1", "view", map[string]any{"path": "a.txt"}, "file body"),
		toolComplete("c1", true),
		step(eventUsage, usage("mai-code-2-flash", 1200, 0, 12, 0, 200, 2e9)),
		step(eventMessage, map[string]any{"messageId": "m2", "content": "It says file body."}),
		step(idle, idling),
	})
	window := &llm.ConversationWindow{Boundary: "w1", DeliveredItems: 1}
	response, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("read a.txt")}, Window: window}, identity())
	if err != nil {
		t.Fatal(err)
	}
	turns := f.host.recordedTurns()
	if len(turns) != 1 || len(turns[0].receipts) != 1 {
		t.Fatalf("records = %+v", turns)
	}
	record := turns[0]
	var texts, calls []string
	for _, item := range record.response.Output {
		if call, ok := item.Data.(llm.ToolCall); ok {
			calls = append(calls, call.CallID)
			if call.Name != "copilot_cli" {
				t.Fatalf("call name = %q", call.Name)
			}
			if !strings.Contains(call.Arguments, `"tool":"view"`) || !strings.Contains(call.Arguments, `"path":"a.txt"`) {
				t.Fatalf("arguments = %s", call.Arguments)
			}
			continue
		}
		texts = append(texts, item.Data.(llm.Message).Text)
	}
	if !slices.Equal(texts, []string{"Let me look."}) || !slices.Equal(calls, []string{"c1"}) {
		t.Fatalf("record output = %+v", record.response.Output)
	}
	if record.response.Usage.InputTokens != 1000 || record.response.Usage.OutputTokens != 10 || record.response.Usage.Charge == nil {
		t.Fatalf("record usage = %+v", record.response.Usage)
	}
	// The first call is the turn's first request usage, and it is handed over
	// once.
	if first := record.response.FirstRequestUsage; first == nil || first.InputTokens != 1000 {
		t.Fatalf("record first request usage = %+v", first)
	}
	if response.FirstRequestUsage != nil {
		t.Fatalf("the final response repeated the first request usage: %+v", response.FirstRequestUsage)
	}
	if response.Usage.InputTokens != 1200 || response.Usage.OutputTokens != 12 {
		t.Fatalf("final usage = %+v", response.Usage)
	}
	if len(response.Output) != 1 || response.Output[0].Data.(llm.Message).Text != "It says file body." {
		t.Fatalf("final output = %+v", response.Output)
	}
	receipt := record.receipts[0]
	if receipt.callID != "c1" || receipt.text != "file body" || receipt.failed || receipt.status != "" || receipt.isError {
		t.Fatalf("receipt = %+v", receipt)
	}
	if receipt.arguments.Tool != "view" {
		t.Fatalf("receipt arguments = %+v", receipt.arguments)
	}
}

// TestRecordsTwoCallsWithTheTextInTheFirst fixes the split of one message's
// two calls: two records, and the text before them only in the first.
func TestRecordsTwoCallsWithTheTextInTheFirst(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventMessage, map[string]any{"messageId": "m1", "content": "Two files."}),
		step(eventUsage, usage("mai-code-2-flash", 500, 0, 5, 0, 50, 1e9)),
		toolStart("c1", "view", map[string]any{"path": "a.txt"}),
		preToolUse("c1", "view", map[string]any{"path": "a.txt"}),
		postToolUse("c1", "view", map[string]any{"path": "a.txt"}, "a body"),
		toolComplete("c1", true),
		toolStart("c2", "view", map[string]any{"path": "b.txt"}),
		preToolUse("c2", "view", map[string]any{"path": "b.txt"}),
		postToolUse("c2", "view", map[string]any{"path": "b.txt"}, "b body"),
		toolComplete("c2", true),
		step(eventMessage, map[string]any{"messageId": "m2", "content": "Done."}),
		step(idle, idling),
	})
	window := &llm.ConversationWindow{Boundary: "w1", DeliveredItems: 1}
	response, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("read both")}, Window: window}, identity())
	if err != nil {
		t.Fatal(err)
	}
	turns := f.host.recordedTurns()
	if len(turns) != 2 {
		t.Fatalf("%d records, want 2", len(turns))
	}
	if len(turns[0].receipts) != 1 || turns[0].receipts[0].callID != "c1" || turns[1].receipts[0].callID != "c2" {
		t.Fatalf("receipts = %+v %+v", turns[0].receipts, turns[1].receipts)
	}
	var firstTexts, secondTexts []string
	for _, item := range turns[0].response.Output {
		if message, ok := item.Data.(llm.Message); ok {
			firstTexts = append(firstTexts, message.Text)
		}
	}
	for _, item := range turns[1].response.Output {
		if message, ok := item.Data.(llm.Message); ok {
			secondTexts = append(secondTexts, message.Text)
		}
	}
	if !slices.Equal(firstTexts, []string{"Two files."}) || len(secondTexts) != 0 {
		t.Fatalf("texts = %q, %q", firstTexts, secondTexts)
	}
	if turns[0].response.Usage.InputTokens != 500 || turns[1].response.Usage.InputTokens != 0 || turns[1].response.Usage.Unknown == nil {
		t.Fatalf("usage = %+v, %+v", turns[0].response.Usage, turns[1].response.Usage)
	}
	if turns[0].response.FirstRequestUsage == nil || turns[1].response.FirstRequestUsage != nil {
		t.Fatalf("first request usage = %+v, %+v", turns[0].response.FirstRequestUsage, turns[1].response.FirstRequestUsage)
	}
	if len(response.Output) != 1 || response.Output[0].Data.(llm.Message).Text != "Done." {
		t.Fatalf("final output = %+v", response.Output)
	}
}

// TestRecordsAFailedCallAndAWrittenFile fixes the result of both post hooks:
// postToolUseFailure is a failed receipt, and a successful edit or create
// names the file it wrote.
func TestRecordsAFailedCallAndAWrittenFile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		tool   string
		args   map[string]any
		want   []string
		note   string
		failed bool
	}{
		{name: "an edit", tool: "edit", args: map[string]any{"path": "/w/a.txt", "old_str": "a", "new_str": "b"}, want: []string{"/w/a.txt"}},
		{name: "a create", tool: "create", args: map[string]any{"path": "/w/b.txt", "file_text": "b"}, want: []string{"/w/b.txt"}},
		{name: "an apply_patch", tool: "apply_patch", args: map[string]any{"input": "*** Begin Patch"}},
		{name: "a bash", tool: "bash", args: map[string]any{"command": "touch c.txt", "description": "touch"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeTurn(t, []map[string]any{
				toolStart("c1", tc.tool, tc.args),
				preToolUse("c1", tc.tool, tc.args),
				postToolUse("c1", tc.tool, tc.args, "ok"),
				toolComplete("c1", true),
				step(idle, idling),
			})
			if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("change it")}}, identity()); err != nil {
				t.Fatal(err)
			}
			receipt := f.receipts(t)[0]
			if receipt.text != "ok" || receipt.failed || receipt.isError || receipt.status != "" {
				t.Fatalf("receipt = %+v", receipt)
			}
			if !slices.Equal(receipt.written, tc.want) {
				t.Fatalf("written paths = %q, want %q", receipt.written, tc.want)
			}
		})
	}

	t.Run("a failure", func(t *testing.T) {
		t.Parallel()
		args := map[string]any{"path": "/w/missing.txt"}
		f := newFakeTurn(t, []map[string]any{
			toolStart("c1", "view", args),
			preToolUse("c1", "view", args),
			postToolUseFailure("c1", "view", args, "Path does not exist"),
			toolCompleteWithError("c1", "Path does not exist", map[string]any{"code": "failure", "message": "Path does not exist"}),
			step(idle, idling),
		})
		if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("read it")}}, identity()); err != nil {
			t.Fatal(err)
		}
		receipt := f.receipts(t)[0]
		// A failed call is the Translator's error status, which the Host
		// records as a failed receipt carrying the reason.
		if receipt.text != "Path does not exist" || !receipt.failed || receipt.status != "Path does not exist" || receipt.isError {
			t.Fatalf("receipt = %+v", receipt)
		}
	})
}

// TestRecordsACallThePostHookNeverReported fixes a call Unreal refused: the
// CLI sends no post hook, only tool.execution_complete with the refusal, and
// that is the call's receipt. A call the CLI's own rules refused is not one of
// these: U22 runs it in Unreal's shell (u22_test.go).
func TestRecordsACallThePostHookNeverReported(t *testing.T) {
	t.Parallel()
	const refusal = "Denied by preToolUse hook: Unreal Agent does not approve this call."
	for _, tc := range []struct {
		name     string
		readOnly bool
		steps    []map[string]any
		text     string
	}{
		{name: "a gate's denial", readOnly: true, text: refusal,
			steps: []map[string]any{
				toolStart("c1", "bash", map[string]any{"command": "rm -rf build"}),
				preToolUse("c1", "bash", map[string]any{"command": "rm -rf build"}),
				toolCompleteWithError("c1", refusal, map[string]any{"code": "denied", "message": refusal}),
			}},
		{name: "permission's rejection", text: "The user rejected this tool call.",
			steps: []map[string]any{
				toolStart("c1", "bash", map[string]any{"command": "rm -rf build"}),
				step(eventPermissionRequested, map[string]any{"requestId": "r1", "permissionRequest": map[string]any{
					"kind": "shell", "toolCallId": "c1", "fullCommandText": "rm -rf build"}}),
				await(methodPermissionAnswer),
				step(eventPermissionCompleted, map[string]any{"requestId": "r1", "toolCallId": "c1", "result": map[string]any{"kind": "denied-interactively-by-user"}}),
				toolCompleteWithError("c1", "The user rejected this tool call.", map[string]any{"code": "denied", "message": "The user rejected this tool call."}),
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			steps := append(slices.Clone(tc.steps), step(eventMessage, map[string]any{"messageId": "m1", "content": "Could not."}), step(idle, idling))
			f := newFakeTurn(t, steps)
			// Unreal refuses the call, so the post hook the CLI would send for
			// a call that ran never comes: its gate in Read Only, or its
			// permission answer.
			f.decide = func(context.Context, permissionRequestedData) (bool, string) { return false, refusal }
			ctx := t.Context()
			if tc.readOnly {
				ctx, _, _ = modeContext(t, permission.ReadOnly)
			}
			if _, err := f.respondWith(t, ctx, llm.Request{Model: selected, Input: []llm.Item{user("clean")}}, identity()); err != nil {
				t.Fatal(err)
			}
			receipt := f.receipts(t)[0]
			if receipt.text != tc.text || !receipt.failed || receipt.status != tc.text {
				t.Fatalf("receipt = %+v, want the denial %q", receipt, tc.text)
			}
			if calls := len(f.host.commands); calls != 0 {
				t.Fatalf("Unreal's Bash ran %q, want nothing", f.host.commands)
			}
		})
	}
}

// TestRecordsACallOnceBothHooksAndTheEndReported fixes one call's one record:
// a post hook and the tool.execution_complete after it are one call.
func TestRecordsACallOnceBothHooksAndTheEndReported(t *testing.T) {
	t.Parallel()
	args := map[string]any{"command": "echo ok"}
	f := newFakeTurn(t, []map[string]any{
		toolStart("c1", "bash", args),
		preToolUse("c1", "bash", args),
		postToolUse("c1", "bash", args, "ok"),
		// The CLI's tool.execution_complete carries its result too; the
		// post hook's result is the one the model read.
		step(eventToolComplete, map[string]any{"toolCallId": "c1", "success": true, "result": map[string]any{"content": "ok"}}),
		step(idle, idling),
	})
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("echo")}}, identity()); err != nil {
		t.Fatal(err)
	}
	if turns := f.host.recordedTurns(); len(turns) != 1 || len(turns[0].receipts) != 1 {
		t.Fatalf("records = %+v", turns)
	}
}

// TestRecordsTheArgumentsTheCLIRan fixes a command Unreal's gate rewrote: the
// record keeps the rewritten arguments, not the model's.
func TestRecordsTheArgumentsTheCLIRan(t *testing.T) {
	t.Parallel()
	const cli = "/opt/unreal/bin/unreal-agent"
	const stale = "/older/bin/unreal-agent state show"
	f := newFakeTurnConfig(t, []map[string]any{
		toolStart("c1", "bash", map[string]any{"command": stale, "description": "state"}),
		preToolUse("c1", "bash", map[string]any{"command": stale, "description": "state"}),
		postToolUse("c1", "bash", map[string]any{"command": cli + " state show", "description": "state"}, "ok"),
		toolComplete("c1", true),
		step(idle, idling),
	}, func(config *Config) {
		config.Subagents = clihostSubagents(cli)
	})
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("state")}}, identity()); err != nil {
		t.Fatal(err)
	}
	receipt := f.receipts(t)[0]
	var fields map[string]string
	if err := json.Unmarshal(receipt.arguments.Input, &fields); err != nil {
		t.Fatalf("arguments = %s: %v", receipt.arguments.Input, err)
	}
	if fields["command"] != cli+" state show" || fields["description"] != "state" {
		t.Fatalf("recorded arguments = %v, want this Host's command", fields)
	}
}

// TestRecordsASubagentWait fixes the rendezvous around a recorded wait: the
// Host hears about it before the call and that the wait is over after the
// record.
func TestRecordsASubagentWait(t *testing.T) {
	t.Parallel()
	const cli = "/opt/unreal/bin/unreal-agent"
	args := map[string]any{"command": cli + " subagent wait w-1"}
	f := newFakeTurnConfig(t, []map[string]any{
		step(eventUsage, usage("mai-code-2-flash", 100, 0, 1, 0, 10, 1e9)),
		toolStart("c1", "bash", args),
		preToolUse("c1", "bash", args),
		postToolUse("c1", "bash", args, "child done"),
		toolComplete("c1", true),
		step(idle, idling),
	}, func(config *Config) {
		config.Subagents = clihostSubagents(cli)
	})
	var mu sync.Mutex
	var transitions []bool
	opt := identity()
	opt.BeginTools = func(_ context.Context, waitingForChildren bool) error {
		mu.Lock()
		defer mu.Unlock()
		transitions = append(transitions, waitingForChildren)
		return nil
	}
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("wait")}}, opt); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	// The Host's rendezvous is pinned before the first call, the wait is
	// announced at the preToolUse, and the record ends it.
	if want := []bool{false, true, false}; !slices.Equal(transitions, want) {
		t.Fatalf("transitions = %v, want %v", transitions, want)
	}
	if turns := f.host.recordedTurns(); len(turns) != 1 {
		t.Fatalf("records = %+v", turns)
	}
}

// TestRecordFailureEndsTheTurn fixes a rendezvous that fails: Respond returns
// its error and the call's result does not stay for a later record.
func TestRecordFailureEndsTheTurn(t *testing.T) {
	t.Parallel()
	args := map[string]any{"path": "a.txt"}
	f := newFakeTurn(t, []map[string]any{
		toolStart("c1", "view", args),
		preToolUse("c1", "view", args),
		postToolUse("c1", "view", args, "body"),
		toolComplete("c1", true),
		step(idle, idling),
	})
	opt := identity()
	opt.Tools = func(context.Context, llm.Response) ([]llm.ToolOutcome, error) {
		return nil, errors.New("the Host went away")
	}
	_, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("read")}}, opt)
	if err == nil || !strings.Contains(err.Error(), "record Copilot CLI tool calls: the Host went away") {
		t.Fatalf("err = %v", err)
	}
	// The result of a call whose record failed is not left behind.
	status := f.host.translator().Translate(unusedSubmit{}, llm.ToolCall{CallID: "c1", Name: "copilot_cli", Arguments: `{"tool":"view"}`})
	if status.Error == "" || !strings.Contains(status.Error, "reported no result") {
		t.Fatalf("the result stayed: %+v", status)
	}
}

// TestRecordRendezvousIsRequired fixes the two rendezvous the route needs, as
// claudeagent's needs them.
func TestRecordRendezvousIsRequired(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	binary := filepath.Join(dir, "copilot")
	if _, err := NewClient(Config{Binary: binary, Directory: dir}); err == nil {
		t.Fatal("NewClient without Results was accepted")
	} else {
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != "results_required" {
			t.Fatalf("err = %v", err)
		}
	}
	results := observed.NewResults()
	if _, err := NewClient(Config{Binary: binary, Directory: dir, Results: results}); err != nil {
		t.Fatalf("NewClient with Results: %v", err)
	}
	f := newFakeTurn(t, []map[string]any{step(idle, idling)})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_, err := f.Respond(ctx, llm.Request{Model: selected, Input: []llm.Item{user("hi")}}, identity())
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "tool_rendezvous_required" {
		t.Fatalf("err = %v", err)
	}
}

// unusedSubmit is an operation submitter that no test uses.
type unusedSubmit struct{}

func (unusedSubmit) Submit(operation.Spec) operation.ID { return "op" }

// TestRecordsTheTurnsUsageWhateverEndedIt fixes the one provider_usage line
// per model: a successful turn, a session.error, and a cancelled turn each
// report the calls the CLI made, per model.
func TestRecordsTheTurnsUsageWhateverEndedIt(t *testing.T) {
	t.Parallel()
	calls := func(model string, input, output int64) map[string]any {
		return usage(model, input, 0, output, 0, 10, 1e9)
	}
	for _, tc := range []struct {
		name    string
		steps   []map[string]any
		cancel  bool
		want    map[string][2]int64 // model -> input, output
		success bool
	}{
		{name: "success", success: true,
			steps: []map[string]any{
				step(eventUsage, calls("mai-code-2-flash", 100, 10)),
				toolStart("c1", "view", map[string]any{"path": "a.txt"}),
				preToolUse("c1", "view", map[string]any{"path": "a.txt"}),
				postToolUse("c1", "view", map[string]any{"path": "a.txt"}, "body"),
				toolComplete("c1", true),
				step(eventUsage, calls("mai-code-2-flash", 200, 20)),
				step(eventMessage, map[string]any{"messageId": "m1", "content": "Done."}),
				step(idle, idling),
			},
			want: map[string][2]int64{"mai-code-2-flash": {300, 30}}},
		{name: "a failure",
			steps: []map[string]any{
				step(eventUsage, calls("mai-code-2-flash", 100, 10)),
				step(eventError, map[string]any{"errorType": "rate_limit", "message": "Too many requests"}),
				step(idle, idling),
			},
			want: map[string][2]int64{"mai-code-2-flash": {100, 10}}},
		{name: "a cancel", cancel: true,
			steps: []map[string]any{
				step(eventUsage, calls("mai-code-2-flash", 100, 10)),
				step(eventMessageDelta, map[string]any{"messageId": "m1", "deltaContent": "Wor"}),
				await(methodSessionAbort),
				step(idle, map[string]any{"aborted": true, "mode": "interactive"}),
			},
			want: map[string][2]int64{"mai-code-2-flash": {100, 10}}},
		{name: "two models", success: true,
			steps: []map[string]any{
				step(eventUsage, calls("mai-code-2-flash", 100, 10)),
				step(eventModelChange, map[string]any{"source": "automatic", "previousModel": "mai-code-2-flash", "newModel": "gpt-other"}),
				step(eventUsage, calls("gpt-other", 300, 30)),
				step(eventMessage, map[string]any{"messageId": "m1", "content": "Done."}),
				step(idle, idling),
			},
			want: map[string][2]int64{"mai-code-2-flash": {100, 10}, "gpt-other": {300, 30}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeTurn(t, tc.steps)
			var r recorder
			opt := r.options(identity())
			ctx := t.Context()
			var cancel context.CancelFunc
			if tc.cancel {
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
				opt.Progress = func(llm.Progress) { cancel() }
				f.abortWait = time.Minute
			}
			response, err := f.respondWith(t, ctx, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, opt)
			if tc.cancel {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("err = %v", err)
				}
			} else if tc.success && err != nil {
				t.Fatal(err)
			} else if !tc.success {
				var failure *Error
				if !errors.As(err, &failure) {
					t.Fatalf("err = %v", err)
				}
			}
			// One line per model, and their sum is the turn's whole usage.
			var lines int
			var input, output int64
			for _, a := range r.activities {
				if a.Kind != "provider_usage" {
					continue
				}
				if a.ID != "turn-1" || a.Provider != ProviderID || a.Usage == nil || a.EndedAt.IsZero() {
					t.Fatalf("provider usage = %+v", a)
				}
				lines++
				input += a.Usage.InputTokens
				output += a.Usage.OutputTokens
			}
			if lines != len(tc.want) {
				t.Fatalf("%d provider usage lines, want %d: %+v", lines, len(tc.want), r.activities)
			}
			for model, want := range tc.want {
				found := false
				for _, a := range r.activities {
					if a.Kind == "provider_usage" && a.Model == model {
						found = true
						if a.Usage.InputTokens != want[0] || a.Usage.OutputTokens != want[1] {
							t.Fatalf("%s = %+v, want %v", model, a.Usage, want)
						}
					}
				}
				if !found {
					t.Fatalf("no provider usage line for %s: %+v", model, r.activities)
				}
			}
			if !tc.success || tc.cancel {
				return
			}
			// A successful turn's lines also equal what all its responses
			// report: the records and the final one.
			var reported llm.Usage
			var charge float64
			sum := func(u llm.Usage) {
				reported.InputTokens += u.InputTokens
				reported.OutputTokens += u.OutputTokens
				reported.CachedInputTokens += u.CachedInputTokens
				reported.CacheWriteInputTokens += u.CacheWriteInputTokens
				reported.ReasoningTokens += u.ReasoningTokens
				if u.Charge != nil && u.Charge.Charged != nil {
					charge += *u.Charge.Charged
				}
			}
			for _, turn := range f.host.recordedTurns() {
				sum(turn.response.Usage)
			}
			sum(response.Usage)
			var lineCharge float64
			for _, a := range r.activities {
				if a.Kind == "provider_usage" && a.Usage.Charge != nil && a.Usage.Charge.Charged != nil {
					lineCharge += *a.Usage.Charge.Charged
				}
			}
			if reported.InputTokens != input || reported.OutputTokens != output || lineCharge != charge || charge == 0 {
				t.Fatalf("responses = %+v (charge %v), provider usage = %d/%d (charge %v)", reported, charge, input, output, lineCharge)
			}
		})
	}
}

// TestRecordedUsageIsRecordedOncePerModel fixes one line per run: a second
// record of the same model is the same line.
func TestRecordedUsageIsRecordedOncePerModel(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventUsage, usage("mai-code-2-flash", 100, 0, 10, 0, 10, 1e9)),
		step(eventMessage, map[string]any{"messageId": "m1", "content": "Done."}),
		step(idle, idling),
	})
	var r recorder
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, r.options(identity())); err != nil {
		t.Fatal(err)
	}
	var lines int
	for _, a := range r.activities {
		if a.Kind == "provider_usage" {
			lines++
		}
	}
	if lines != 1 {
		t.Fatalf("%d provider usage lines: %+v", lines, r.activities)
	}
}

func clihostSubagents(cli string) clihost.SubagentCLI {
	return clihost.SubagentCLI{Binary: cli, ContextCommand: cli, Socket: "/run/host.sock"}
}
