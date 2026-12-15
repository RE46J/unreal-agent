package claudeagent

import (
	"context"
	"encoding/json/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

// launches counts how many times the fake CLI was started through its
// recorded argv path.
func (h *harness) launches(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(h.args + ".launches")
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "launch\n")
}

// launch reads the last launch's argv and message.
func (h *harness) launch(t *testing.T) ([]string, string) {
	t.Helper()
	args := strings.Split(read(t, h.args), "\n")
	return args, read(t, h.args+".prompt")
}

// idleRecords collects the activity the keep-alive leaves behind.
type idleRecords struct {
	mu      sync.Mutex
	records []llm.ActivityRecord
}

func (r *idleRecords) record(_ context.Context, record llm.ActivityRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, record)
	return nil
}

func (r *idleRecords) snapshot() []llm.ActivityRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.records)
}

// windowedTurn runs the real turn twice in the same window: the second launch
// resumes the conversation of the first, which is the call a keep-alive must
// repeat.
func windowedTurn(t *testing.T, h *harness, ctx context.Context, boundary string, records *idleRecords) llm.RequestOptions {
	t.Helper()
	bindings := map[string]llm.ConversationBinding{}
	request := llm.Request{
		Model:  llm.Model{ID: "opus", ReasoningEffort: llm.ReasoningEffortMax},
		Window: &llm.ConversationWindow{Boundary: boundary, DeliveredItems: 1},
		Input:  []llm.Item{user("keep the cache")},
	}
	options := func() llm.RequestOptions {
		return llm.RequestOptions{
			Identity:             llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-real"},
			Tools:                h.tools,
			RecordActivity:       records.record,
			ConversationBindings: bindings,
			RecordConversationBinding: func(_ context.Context, binding llm.ConversationBinding) error {
				bindings[binding.Provider] = binding
				return nil
			},
		}
	}
	for range 2 {
		if _, err := h.client.Respond(ctx, request, options()); err != nil {
			t.Fatal(err)
		}
	}
	return options()
}

// The keep-alive repeats the real resumed call: only the message and one flag
// differ, so Claude Code reads the same cached prefix.
func TestIdleDiffersFromARealTurnOnlyInTheMessageAndOneFlag(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "echo")
	ctx, _, _ := withMode(t, permission.FullAccess)
	var records idleRecords
	options := windowedTurn(t, h, ctx, "window-1", &records)
	realArgs, realPrompt := h.launch(t)
	if !slices.Contains(realArgs, "--resume") {
		t.Fatalf("the second real turn did not resume: %q", realArgs)
	}
	launches := h.launches(t)
	h.client.Idle(ctx, llm.Request{Model: llm.Model{ID: "opus", ReasoningEffort: llm.ReasoningEffortMax}, Window: &llm.ConversationWindow{Boundary: "window-1"}}, options)
	if got := h.launches(t); got != launches+1 {
		t.Fatalf("keep-alive launches = %d, want one more than %d", got, launches)
	}
	idleArgs, idlePrompt := h.launch(t)
	if idlePrompt != keepAlivePrompt {
		t.Fatalf("keep-alive message = %q", idlePrompt)
	}
	if realPrompt == keepAlivePrompt {
		t.Fatal("the real turn sent the keep-alive's message")
	}
	added := slices.Clone(idleArgs)
	index := slices.Index(added, "--resume")
	if index < 0 || index+2 >= len(added) || added[index+2] != noSessionPersistence {
		t.Fatalf("keep-alive argv lacks %s after --resume: %q", noSessionPersistence, added)
	}
	added = slices.Delete(added, index+2, index+3)
	if diff := argvDifference(added, realArgs); diff != "" {
		t.Fatalf("keep-alive argv differs beyond the one flag: %s\nreal %q\nidle %q", diff, realArgs, added)
	}
	if resume := realArgs[slices.Index(realArgs, "--resume")+1]; !strings.Contains(strings.Join(idleArgs, "\n"), "--resume\n"+resume) {
		t.Fatalf("keep-alive resumed %q, want %q", idleArgs, resume)
	}
}

// A window's own conversation is resumed; an unknown one, or another
// window's, starts no CLI at all.
func TestIdleResumesOnlyTheWindowsOwnConversation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		boundary string
		binding  llm.ConversationBinding
	}{
		{name: "same window", boundary: "window-1", binding: llm.ConversationBinding{Provider: ProviderID, ID: "conversation-1", Boundary: "window-1"}},
		{name: "other window", boundary: "window-2", binding: llm.ConversationBinding{Provider: ProviderID, ID: "conversation-1", Boundary: "window-1"}},
		{name: "no binding", boundary: "window-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "echo")
			var records idleRecords
			options := llm.RequestOptions{
				Identity:             llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-1"},
				RecordActivity:       records.record,
				ConversationBindings: map[string]llm.ConversationBinding{ProviderID: tc.binding},
				RecordConversationBinding: func(context.Context, llm.ConversationBinding) error {
					t.Error("keep-alive recorded a conversation binding")
					return nil
				},
			}
			h.client.Idle(t.Context(), llm.Request{Window: &llm.ConversationWindow{Boundary: tc.boundary}}, options)
			if launches := h.launches(t); launches != boolInt(tc.binding.ID != "" && tc.binding.Boundary == tc.boundary) {
				t.Fatalf("keep-alive launches = %d for %+v in %q", launches, tc.binding, tc.boundary)
			}
			if launches := h.launches(t); launches == 0 {
				return
			}
			args, _ := h.launch(t)
			if resume := flagValue(args, "--resume"); resume != tc.binding.ID {
				t.Fatalf("keep-alive resumed %q, want %q", resume, tc.binding.ID)
			}
			if slices.Contains(args, "--session-id") {
				t.Fatalf("keep-alive created a conversation: %q", args)
			}
		})
	}
}

// Without a window the Session's conversation is repeated, resumed or not.
func TestIdleWithoutAWindowUsesTheSessionsConversation(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "echo")
	h.client.Idle(t.Context(), llm.Request{}, llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-1"}})
	if launches := h.launches(t); launches != 1 {
		t.Fatalf("keep-alive launches = %d, want 1", launches)
	}
	args, _ := h.launch(t)
	if resume := flagValue(args, "--resume"); resume != sessionUUID("", "session-1") {
		t.Fatalf("keep-alive resumed %q, want the Session conversation", resume)
	}
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

// argvDifference names the first argument that differs, comparing a JSON value
// by content: --settings is one object and its key order is not the launch's.
func argvDifference(got, want []string) string {
	if len(got) != len(want) {
		return "argument count " + strconv.Itoa(len(got)) + " vs " + strconv.Itoa(len(want))
	}
	for i := range got {
		if got[i] != want[i] && normalizeJSON(got[i]) != normalizeJSON(want[i]) {
			return "argument " + strconv.Itoa(i) + ": " + got[i] + " vs " + want[i]
		}
	}
	return ""
}

func normalizeJSON(value string) string {
	var object map[string]any
	if json.Unmarshal([]byte(value), &object) != nil {
		return value
	}
	data, err := json.Marshal(object, json.Deterministic(true))
	if err != nil {
		return value
	}
	return string(data)
}

// Every tool request is refused without asking Unreal's approver, and the
// batch boundary records nothing.
func TestIdleRefusesEveryToolWithoutAskingUnreal(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "keepalive")
	ctx, controller, _ := withMode(t, permission.Ask)
	var asked sync.Map
	controller.RecordApproval = func(approval permission.Approval) {
		asked.Store(approval.Request.ID, true)
	}
	var records idleRecords
	h.client.Idle(ctx, llm.Request{}, llm.RequestOptions{
		Identity: llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-1"},
		Tools: func(context.Context, llm.Response) ([]llm.ToolOutcome, error) {
			t.Error("keep-alive used Unreal's tool bridge")
			return nil, nil
		},
		BeginTools:     func(context.Context, bool) error { t.Error("keep-alive pinned a tool rendezvous"); return nil },
		RecordActivity: records.record,
		RecordConversation: func(context.Context, llm.ConversationRecord) error {
			t.Error("keep-alive recorded the conversation size")
			return nil
		},
	})
	if launches := h.launches(t); launches != 1 {
		t.Fatalf("keep-alive launches = %d, want 1 (the fake refuses a tool by exiting)", launches)
	}
	if ids := askedKeys(&asked); len(ids) != 0 {
		t.Fatalf("keep-alive asked Unreal for %v", ids)
	}
	if pending := controller.Snapshot().Pending; len(pending) != 0 {
		t.Fatalf("keep-alive left approvals pending: %+v", pending)
	}
	if got := h.progress.String(); got != "" {
		t.Fatalf("keep-alive showed progress %q", got)
	}
}

func askedKeys(m *sync.Map) []any {
	var keys []any
	m.Range(func(key, _ any) bool { keys = append(keys, key); return true })
	return keys
}

// The usage of the keep-alive is recorded under its own turn ID and reason,
// including the call's own startup record, and nothing else.
func TestIdleRecordsOnlyItsUsage(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "echo")
	var records idleRecords
	before := time.Now().Unix()
	h.client.Idle(t.Context(), llm.Request{Model: llm.Model{ID: "opus"}}, llm.RequestOptions{
		Identity:       llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-1"},
		RecordActivity: records.record,
		RecordConversation: func(context.Context, llm.ConversationRecord) error {
			t.Error("keep-alive recorded the conversation size")
			return nil
		},
		RecordConversationBinding: func(context.Context, llm.ConversationBinding) error {
			t.Error("keep-alive recorded a conversation binding")
			return nil
		},
	})
	var usage []llm.ActivityRecord
	var startup bool
	for _, record := range records.snapshot() {
		if !strings.HasPrefix(record.ID, "turn-1:keepalive:") {
			t.Fatalf("keep-alive activity %q has ID %q", record.Kind, record.ID)
		}
		switch record.Kind {
		case "claude_usage", "provider_usage":
			if record.Reason != "cache_keepalive" || record.Usage == nil || record.Provider != ProviderID {
				t.Fatalf("keep-alive usage = %+v", record)
			}
			usage = append(usage, record)
		case "claude_startup":
			// The keep-alive's own timing shares its ID; its reason stays the
			// interval it measured.
			if record.Provider != ProviderID {
				t.Fatalf("keep-alive startup = %+v", record)
			}
			startup = true
		}
	}
	if len(usage) == 0 || !startup {
		t.Fatalf("keep-alive usage = %+v, startup = %t", usage, startup)
	}
	_, seconds, found := strings.Cut(usage[0].ID, ":keepalive:")
	at, err := strconv.ParseInt(seconds, 10, 64)
	if !found || err != nil || at < before {
		t.Fatalf("keep-alive ID %q does not carry the start time (before %d)", usage[0].ID, before)
	}
}
