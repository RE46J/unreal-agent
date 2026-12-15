package claudeagent

import (
	"context"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/tool/observed"
)

func TestIdleLogsSkippedConversationWithoutPrivateIDs(t *testing.T) {
	var log strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	h := newHarness(t, "echo")
	request := llm.Request{Window: &llm.ConversationWindow{Boundary: "new-window"}}
	opt := llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: "parent", TurnID: "turn-1"}}
	h.client.Idle(t.Context(), request, opt)
	opt.ConversationBindings = map[string]llm.ConversationBinding{ProviderID: {ID: "private-id", Boundary: "old-window"}}
	h.client.Idle(t.Context(), request, opt)
	got := log.String()
	if strings.Count(got, "\n") != 2 || !strings.Contains(got, "reason=missing_binding") || !strings.Contains(got, "reason=window_mismatch") || strings.Contains(got, "private-id") {
		t.Fatalf("unexpected keep-alive diagnostics: %q", got)
	}
}

// A conversation Claude Code no longer has is left to expire: the keep-alive
// neither starts a fresh conversation nor repeats the failed call.
func TestIdleDoesNotRecreateAMissingConversation(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "missing")
	h.client.Idle(t.Context(), llm.Request{}, llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-1"}})
	if launches := h.launches(t); launches != 1 {
		t.Fatalf("keep-alive launches = %d, want one and no retry", launches)
	}
	args := strings.Split(read(t, h.args), "\n")
	if slices.Contains(args, "--session-id") {
		t.Fatalf("keep-alive created a conversation: %q", args)
	}
	if resume := flagValue(args, "--resume"); resume != sessionUUID("", "session-1") {
		t.Fatalf("keep-alive resumed %q", resume)
	}
	if !slices.Contains(args, noSessionPersistence) {
		t.Fatalf("keep-alive did not keep out of Claude Code's record: %q", args)
	}
}

// A keep-alive does not wait for a CLI that is missing or being updated.
func TestIdleGivesUpWhenTheCLIIsUnavailable(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	client, err := NewClient(Config{Binary: filepath.Join(directory, "claude-missing"), Directory: directory, Results: observed.NewResults()})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Idle(t.Context(), llm.Request{}, llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-1"}})
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("keep-alive waited for a missing CLI instead of giving up")
	}
}

// A real turn holding the conversation lock keeps the keep-alive waiting; it
// never overlaps the turn's process.
func TestIdleWaitsForTheConversationsLock(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "echo")
	base := sessionUUID("", "session-1")
	unlock, err := h.client.lockConversation(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	var started sync.WaitGroup
	started.Add(1)
	launched := make(chan struct{})
	go func() {
		started.Done()
		h.client.Idle(context.WithoutCancel(t.Context()), llm.Request{}, llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-1"}})
		close(launched)
	}()
	started.Wait()
	select {
	case <-launched:
		t.Fatal("keep-alive ran while the real turn held the conversation")
	case <-time.After(200 * time.Millisecond):
	}
	if launches := h.launches(t); launches != 0 {
		t.Fatalf("keep-alive launched %d processes while the conversation was locked", launches)
	}
	unlock()
	select {
	case <-launched:
	case <-time.After(20 * time.Second):
		t.Fatal("keep-alive did not run after the conversation was released")
	}
	if launches := h.launches(t); launches != 1 {
		t.Fatalf("keep-alive launches = %d, want 1", launches)
	}
}

// An empty Session identity has no conversation to repeat.
func TestIdleWithoutASessionDoesNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "echo")
	h.client.Idle(t.Context(), llm.Request{}, llm.RequestOptions{})
	if launches := h.launches(t); launches != 0 {
		t.Fatalf("keep-alive launched %d processes without a Session", launches)
	}
}
