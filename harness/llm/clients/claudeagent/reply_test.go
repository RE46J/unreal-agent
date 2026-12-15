package claudeagent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

// replyOptions is the working turn's options as the coordinator keeps them
// for its last real call.
func replyOptions(h *harness, bindings map[string]llm.ConversationBinding) llm.RequestOptions {
	return llm.RequestOptions{
		Identity:             llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-real"},
		Tools:                h.tools,
		ConversationBindings: bindings,
	}
}

// The forked reply repeats the real resumed call: only the message, the
// flags --fork-session and --no-session-persistence, and the restricted
// --tools value differ.
func TestReplyDiffersFromARealTurnOnlyInForkFlagsAndTools(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "echo")
	ctx, _, _ := withMode(t, permission.FullAccess)
	bindings := map[string]llm.ConversationBinding{}
	request := llm.Request{
		Model:  llm.Model{ID: "opus", ReasoningEffort: llm.ReasoningEffortMax},
		Window: &llm.ConversationWindow{Boundary: "window-1", DeliveredItems: 1},
		Input:  []llm.Item{user("keep the cache")},
	}
	options := func() llm.RequestOptions {
		o := replyOptions(h, bindings)
		o.RecordConversationBinding = func(_ context.Context, b llm.ConversationBinding) error {
			bindings[b.Provider] = b
			return nil
		}
		o.RecordActivity = func(context.Context, llm.ActivityRecord) error { return nil }
		return o
	}
	// Two real turns: the second resumes, which is the call Reply must repeat.
	for range 2 {
		if _, err := h.client.Respond(ctx, request, options()); err != nil {
			t.Fatal(err)
		}
	}
	realArgs, realPrompt := h.launch(t)
	if !slices.Contains(realArgs, "--resume") {
		t.Fatalf("the second real turn did not resume: %q", realArgs)
	}
	launches := h.launches(t)

	result, err := h.client.Reply(ctx, llm.ReplyRequest{
		Request: request,
		Options: options(),
		Prompt:  "user asks: what is happening?",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := h.launches(t); got != launches+1 {
		t.Fatalf("reply launches = %d, want one more than %d", got, launches)
	}
	replyArgs, replyPrompt := h.launch(t)
	if replyPrompt != "user asks: what is happening?" {
		t.Fatalf("reply message = %q", replyPrompt)
	}
	if realPrompt == replyPrompt {
		t.Fatal("the real turn sent the reply's message")
	}
	if !strings.Contains(result.Text, "user asks: what is happening?") {
		t.Fatalf("reply text = %q, want the fake echo of the prompt", result.Text)
	}
	// --tools carries the restricted list instead of the real turn's.
	if got := flagValue(replyArgs, "--tools"); got != "Read,Grep,Glob" {
		t.Fatalf("reply --tools = %q, want Read,Grep,Glob", got)
	}
	if got := flagValue(realArgs, "--tools"); got != enabledTools {
		t.Fatalf("real --tools = %q, want %q", got, enabledTools)
	}
	// After --resume <session> come exactly --fork-session and
	// --no-session-persistence.
	index := slices.Index(replyArgs, "--resume")
	if index < 0 || index+3 >= len(replyArgs) || replyArgs[index+2] != "--fork-session" || replyArgs[index+3] != noSessionPersistence {
		t.Fatalf("reply argv lacks fork flags after --resume: %q", replyArgs)
	}
	// Removing the three reply-only differences leaves the real argv.
	reduced := slices.Clone(replyArgs)
	reduced = slices.Delete(reduced, index+2, index+4)
	toolsIndex := slices.Index(reduced, "--tools")
	if toolsIndex < 0 || toolsIndex+1 >= len(reduced) {
		t.Fatalf("reply argv lacks --tools: %q", reduced)
	}
	reduced[toolsIndex+1] = enabledTools
	if diff := argvDifference(reduced, realArgs); diff != "" {
		t.Fatalf("reply argv differs beyond fork flags and tools: %s\nreal %q\nreply %q", diff, realArgs, reduced)
	}
	if resume := realArgs[slices.Index(realArgs, "--resume")+1]; flagValue(replyArgs, "--resume") != resume {
		t.Fatalf("reply resumed %q, want %q", flagValue(replyArgs, "--resume"), resume)
	}
	if slices.Contains(replyArgs, "--session-id") {
		t.Fatalf("reply created a conversation instead of forking: %q", replyArgs)
	}
	// --disallowedTools is unchanged.
	if flagValue(replyArgs, "--disallowedTools") != disallowedTools {
		t.Fatalf("reply --disallowedTools = %q, want %q", flagValue(replyArgs, "--disallowedTools"), disallowedTools)
	}
}

// With no window the Session's conversation is forked, as the keep-alive
// repeats it.
func TestReplyWithoutAWindowForksTheSessionsConversation(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "echo")
	result, err := h.client.Reply(t.Context(), llm.ReplyRequest{
		Request: llm.Request{Model: llm.Model{ID: "opus"}},
		Options: llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-1"}},
		Prompt:  "hello?",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Text == "" {
		t.Fatal("reply returned no text")
	}
	args, prompt := h.launch(t)
	if prompt != "hello?" {
		t.Fatalf("reply message = %q", prompt)
	}
	if resume := flagValue(args, "--resume"); resume != sessionUUID("", "session-1") {
		t.Fatalf("reply resumed %q, want the Session conversation", resume)
	}
	if !slices.Contains(args, "--fork-session") || !slices.Contains(args, noSessionPersistence) {
		t.Fatalf("reply argv lacks fork flags: %q", args)
	}
}

// A window's own conversation is forked; an unknown one, another window's,
// or a Session with no identity cannot be forked and starts no CLI.
func TestReplyNeedsAnExistingConversation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		request llm.Request
		options llm.RequestOptions
	}{
		{
			name:    "window without binding",
			request: llm.Request{Window: &llm.ConversationWindow{Boundary: "window-1"}},
			options: llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-1"}},
		},
		{
			name:    "other window's binding",
			request: llm.Request{Window: &llm.ConversationWindow{Boundary: "window-2"}},
			options: llm.RequestOptions{
				Identity:             llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-1"},
				ConversationBindings: map[string]llm.ConversationBinding{ProviderID: {Provider: ProviderID, ID: "conversation-1", Boundary: "window-1"}},
			},
		},
		{
			name:    "missing session identity",
			request: llm.Request{},
			options: llm.RequestOptions{Identity: llm.RequestIdentity{TurnID: "turn-1"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, "echo")
			_, err := h.client.Reply(t.Context(), llm.ReplyRequest{Request: tc.request, Options: tc.options, Prompt: "hello?"})
			if !errors.Is(err, errors.ErrUnsupported) {
				t.Fatalf("Reply error = %v, want ErrUnsupported", err)
			}
			if !errors.Is(err, ErrNoConversation) {
				t.Fatalf("Reply error = %v, want ErrNoConversation", err)
			}
			if launches := h.launches(t); launches != 0 {
				t.Fatalf("Reply started %d launches, want 0", launches)
			}
		})
	}
}

// A window's own binding is forked and resumed by its ID.
func TestReplyForksOnlyTheWindowsOwnConversation(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "echo")
	_, err := h.client.Reply(t.Context(), llm.ReplyRequest{
		Request: llm.Request{Window: &llm.ConversationWindow{Boundary: "window-1"}},
		Options: llm.RequestOptions{
			Identity:             llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-1"},
			ConversationBindings: map[string]llm.ConversationBinding{ProviderID: {Provider: ProviderID, ID: "conversation-1", Boundary: "window-1"}},
			RecordConversationBinding: func(context.Context, llm.ConversationBinding) error {
				t.Error("reply recorded a conversation binding")
				return nil
			},
		},
		Prompt: "hello?",
	})
	if err != nil {
		t.Fatal(err)
	}
	args, _ := h.launch(t)
	if resume := flagValue(args, "--resume"); resume != "conversation-1" {
		t.Fatalf("reply resumed %q, want conversation-1", resume)
	}
	if slices.Contains(args, "--session-id") {
		t.Fatalf("reply created a conversation: %q", args)
	}
}

// Read is allowed at both gates without asking Unreal; Write and Bash are
// refused, nothing is recorded through the batch boundary, and no tool
// rendezvous, conversation record or human approval happens.
func TestReplyAllowsReadAndRefusesWriteAndBash(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "reply")
	ctx, controller, _ := withMode(t, permission.Ask)
	var asked sync.Map
	controller.RecordApproval = func(a permission.Approval) { asked.Store(a.Request.ID, true) }
	var records idleRecords
	result, err := h.client.Reply(ctx, llm.ReplyRequest{
		Request: llm.Request{},
		Options: llm.RequestOptions{
			Identity:       llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-1"},
			RecordActivity: records.record,
			Tools: func(context.Context, llm.Response) ([]llm.ToolOutcome, error) {
				t.Error("reply used Unreal's tool bridge")
				return nil, nil
			},
			BeginTools: func(context.Context, bool) error { t.Error("reply pinned a tool rendezvous"); return nil },
			RecordConversation: func(context.Context, llm.ConversationRecord) error {
				t.Error("reply recorded the conversation size")
				return nil
			},
			RecordConversationBinding: func(context.Context, llm.ConversationBinding) error {
				t.Error("reply recorded a conversation binding")
				return nil
			},
		},
		Prompt: "what does sample.txt say?",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Text != "answer" {
		t.Fatalf("reply text = %q, want answer", result.Text)
	}
	if ids := askedKeys(&asked); len(ids) != 0 {
		t.Fatalf("reply asked Unreal for %v", ids)
	}
	if pending := controller.Snapshot().Pending; len(pending) != 0 {
		t.Fatalf("reply left approvals pending: %+v", pending)
	}
	if got := records.snapshot(); len(got) != 0 {
		t.Fatalf("reply recorded %d activity records, want 0: %+v", len(got), got)
	}
	if result.Usage.InputTokens == 0 && result.Usage.OutputTokens == 0 && result.Usage.CachedInputTokens == 0 {
		t.Fatalf("reply usage = %+v, want the fake's reported usage", result.Usage)
	}
}

// The fork runs beside a working turn that holds the conversation lock: it
// does not wait for the lock.
func TestReplyRunsWhileTheWorkingTurnHoldsTheLock(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "echo")
	ctx := t.Context()
	// Hold the conversation lock the way Respond does, from a goroutine
	// that keeps it until the reply has finished.
	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		unlock, err := h.client.lockConversation(ctx, sessionUUID("", "session-1"))
		if err != nil {
			t.Error(err)
			close(locked)
			return
		}
		close(locked)
		<-release
		unlock()
	}()
	<-locked
	replyDone := make(chan error, 1)
	go func() {
		_, err := h.client.Reply(ctx, llm.ReplyRequest{
			Request: llm.Request{},
			Options: llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-1"}},
			Prompt:  "hello?",
		})
		replyDone <- err
	}()
	select {
	case err := <-replyDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Reply waited for the conversation lock")
	}
	close(release)
	<-done
	if launches := h.launches(t); launches != 1 {
		t.Fatalf("reply launches = %d, want 1", launches)
	}
}

// FirstTextMS comes before TotalMS and both are measured.
func TestReplyMeasuresFirstTextAndTotal(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "reply")
	result, err := h.client.Reply(t.Context(), llm.ReplyRequest{
		Request: llm.Request{},
		Options: llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-1"}},
		Prompt:  "what does sample.txt say?",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.FirstTextMS <= 0 {
		t.Fatalf("FirstTextMS = %d, want positive", result.FirstTextMS)
	}
	if result.TotalMS < result.FirstTextMS {
		t.Fatalf("TotalMS = %d is before FirstTextMS = %d", result.TotalMS, result.FirstTextMS)
	}
	if result.TotalMS <= 0 {
		t.Fatalf("TotalMS = %d, want positive", result.TotalMS)
	}
}
