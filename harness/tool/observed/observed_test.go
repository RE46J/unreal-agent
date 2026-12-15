package observed

import (
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

type submitted struct{ specs []operation.Spec }

func (s *submitted) Submit(spec operation.Spec) operation.ID {
	s.specs = append(s.specs, spec)
	return operation.ID("op-1")
}

func completed(spec operation.Spec) operation.Operation {
	return operation.Operation{ID: "op-1", Type: spec.Type, Version: spec.Version, Status: operation.StatusCompleted, State: spec.State}
}

func TestReportedResultBecomesValueReceipt(t *testing.T) {
	results := NewResults()
	translator := New(results)
	results.Put("toolu_1", Result{Content: "The file sample.txt has been updated."})
	ctx := &submitted{}
	status := translator.Translate(ctx, llm.ToolCall{CallID: "toolu_1", Name: "claude_code", Arguments: `{"tool":"Edit","input":{"file_path":"/w/sample.txt"}}`})
	if status.Error != "" || len(ctx.specs) != 1 || ctx.specs[0].Type != operation.TypeValue {
		t.Fatalf("status=%+v specs=%+v", status, ctx.specs)
	}
	op := completed(ctx.specs[0])
	got, err := translator.TranslateResult("toolu_1", status, []operation.Operation{op})
	if err != nil || len(got.Output) != 1 || got.Output[0].Value != "The file sample.txt has been updated." {
		t.Fatalf("result=%+v err=%v", got, err)
	}
	if translator.ResultFailed(status, []operation.Operation{op}) {
		t.Fatal("a successful call was classified as failed")
	}
	// The result is handed over once; a replayed call cannot invent one.
	if again := translator.Translate(&submitted{}, llm.ToolCall{CallID: "toolu_1", Name: "claude_code", Arguments: `{"tool":"Edit"}`}); again.Error == "" {
		t.Fatal("a second Translate reused the reported result")
	}
}

// A denied or failed call is a failed receipt with the reason Claude read, so
// it never shows as a completed record.
func TestReportedErrorIsAFailedReceipt(t *testing.T) {
	results := NewResults()
	translator := New(results)
	results.Put("toolu_2", Result{Content: "PreToolUse:Bash hook error: Unreal Agent is in Read Only mode, so Bash calls are denied.", IsError: true})
	ctx := &submitted{}
	status := translator.Translate(ctx, llm.ToolCall{CallID: "toolu_2", Name: "claude_code", Arguments: `{"tool":"Bash","input":{"command":"curl --version"}}`})
	if len(ctx.specs) != 0 || !strings.Contains(status.Error, "Read Only mode") {
		t.Fatalf("status=%+v specs=%d", status, len(ctx.specs))
	}
	if !translator.ResultFailed(status, nil) {
		t.Fatal("an error result was classified as successful")
	}
	got, err := translator.TranslateResult("toolu_2", status, nil)
	if err != nil || got.Output[0].Value != status.Error {
		t.Fatalf("result=%+v err=%v", got, err)
	}
}

func TestLongResultKeepsHeadAndTail(t *testing.T) {
	results := NewResults()
	translator := New(results)
	original := "HEAD" + strings.Repeat("x", 2*operation.DefaultMaxOutputLength) + "TAIL"
	results.Put("toolu_3", Result{Content: original})
	ctx := &submitted{}
	status := translator.Translate(ctx, llm.ToolCall{CallID: "toolu_3", Name: "claude_code", Arguments: `{"tool":"Read"}`})
	op := completed(ctx.specs[0])
	canonical, err := decode(op)
	if err != nil || canonical.Content != original {
		t.Fatalf("canonical original lost: %d bytes, %v", len(canonical.Content), err)
	}
	got, err := translator.TranslateResult("toolu_3", status, []operation.Operation{op})
	if err != nil {
		t.Fatal(err)
	}
	text := got.Output[0].Value
	if !strings.HasPrefix(text, "HEAD") || !strings.HasSuffix(text, "TAIL") || !strings.Contains(text, "bytes truncated") {
		t.Fatalf("bounded result lost its head, tail or marker: %d chars", len(text))
	}
}

// Each CLI's translator names that CLI and its record tool in its messages;
// Claude Code's stay as they were.
func TestMessagesNameTheCLI(t *testing.T) {
	copilot := func(results *Results) *Translator { return NewFor(results, "Copilot CLI", tool.CopilotCLIName) }
	failed := NewResults()
	failed.Put("call_claude", Result{IsError: true})
	failed.Put("call_copilot", Result{IsError: true})
	for _, c := range []struct {
		translator *Translator
		call       llm.ToolCall
		want       string
	}{
		{New(NewResults()), llm.ToolCall{CallID: "a", Arguments: `{}`}, "claude_code call has no tool name"},
		{New(NewResults()), llm.ToolCall{CallID: "a", Arguments: `{"tool":"Read"}`}, "Claude Code reported no result for this call"},
		{New(nil), llm.ToolCall{CallID: "a", Arguments: `{"tool":"Read"}`}, "Claude Code results are not recorded in this session"},
		{New(failed), llm.ToolCall{CallID: "call_claude", Arguments: `{"tool":"Bash"}`}, "Claude Code reported that the call failed"},
		{copilot(NewResults()), llm.ToolCall{CallID: "a", Arguments: `{}`}, "copilot_cli call has no tool name"},
		{copilot(NewResults()), llm.ToolCall{CallID: "a", Arguments: `{"tool":"view"}`}, "Copilot CLI reported no result for this call"},
		{copilot(nil), llm.ToolCall{CallID: "a", Arguments: `{"tool":"view"}`}, "Copilot CLI results are not recorded in this session"},
		{copilot(failed), llm.ToolCall{CallID: "call_copilot", Arguments: `{"tool":"bash"}`}, "Copilot CLI reported that the call failed"},
	} {
		if status := c.translator.Translate(&submitted{}, c.call); status.Error != c.want {
			t.Errorf("%s: error %q, want %q", c.call.Arguments, status.Error, c.want)
		}
	}
	for translator, want := range map[*Translator]string{New(nil): `claude_code call "x" has 0 operations, want 1`, copilot(nil): `copilot_cli call "x" has 0 operations, want 1`} {
		if _, err := translator.TranslateResult("x", tool.CallStatus{}, nil); err == nil || err.Error() != want {
			t.Errorf("error %v, want %s", err, want)
		}
	}
	// A Copilot CLI call becomes the same value receipt as a Claude Code one.
	results := NewResults()
	results.Put("call_1", Result{Content: "Created file /w/new.txt with 5 characters", WrittenPaths: []string{"/w/new.txt"}})
	ctx := &submitted{}
	status := copilot(results).Translate(ctx, llm.ToolCall{CallID: "call_1", Name: tool.CopilotCLIName, Arguments: `{"tool":"create","input":{"path":"/w/new.txt"}}`})
	if status.Error != "" || len(ctx.specs) != 1 {
		t.Fatalf("status=%+v specs=%d", status, len(ctx.specs))
	}
	canonical, err := decode(completed(ctx.specs[0]))
	if err != nil || canonical.Tool != "create" || canonical.Content != "Created file /w/new.txt with 5 characters" || !canonical.Complete {
		t.Fatalf("canonical=%+v err=%v", canonical, err)
	}
}

func TestCallWithoutReportedResultIsAnError(t *testing.T) {
	translator := New(NewResults())
	status := translator.Translate(&submitted{}, llm.ToolCall{CallID: "toolu_4", Name: "claude_code", Arguments: `{"tool":"Read"}`})
	if status.Error == "" {
		t.Fatal("a call with no reported result was accepted")
	}
	got, err := translator.TranslateResult("toolu_4", status, nil)
	if err != nil || got.Output[0].Value != status.Error {
		t.Fatalf("result=%+v err=%v", got, err)
	}
}
