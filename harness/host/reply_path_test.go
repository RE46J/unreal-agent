package host

import (
	"context"
	"errors"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// Reply must reach next with the Session's conversation state filled in, the
// same way Idle does; the forked call itself records nothing.
func TestProgressAdapterReplyFillsConversationState(t *testing.T) {
	s := progressSession()
	rememberProgressItem(s, sessionstore.Item{Kind: sessionstore.ItemHostRecord, Data: sessionstore.HostRecord{
		Version: 1, Kind: sessionstore.HostContext, Context: &sessionstore.ContextRecord{Kind: "provider_conversation", Conversation: &llm.ConversationRecord{Provider: "claude", InputKnown: true, InputTokens: 250_000}},
	}})
	binding := llm.ConversationBinding{Provider: "claude", ID: "private-id", Boundary: "rec:parent/97"}
	rememberProgressItem(s, sessionstore.Item{Kind: sessionstore.ItemHostRecord, Data: sessionstore.HostRecord{
		Version: 1, Kind: sessionstore.HostContext, Context: &sessionstore.ContextRecord{Kind: sessionstore.ContextConversationBinding, Provider: "claude", ConversationBinding: &binding},
	}})
	a := s.withProgress(replyTestModel{reply: func(_ context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
		if got := req.Options.ConversationBindings["claude"]; got != binding {
			t.Errorf("Reply ConversationBindings[claude] = %+v, want %+v", got, binding)
		}
		if got := req.Options.ConversationTokens["claude"]; got != 250_000 {
			t.Errorf("Reply ConversationTokens[claude] = %d, want 250000", got)
		}
		if req.Options.RecordConversation != nil || req.Options.RecordActivity != nil || req.Options.Progress != nil || req.Options.StartBackground != nil {
			t.Error("Reply must not receive recording/progress/background callbacks")
		}
		return llm.ReplyResult{Text: "answer"}, nil
	}})
	replier, ok := a.(llm.Replier)
	if !ok {
		t.Fatal("progress adapter does not satisfy llm.Replier")
	}
	got, err := replier.Reply(t.Context(), llm.ReplyRequest{
		Request: llm.Request{Model: llm.Model{ID: "fixture"}},
		Prompt:  "question",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "answer" {
		t.Fatalf("Reply text = %q, want answer", got.Text)
	}
}

// replyTestModel is a model that also answers the forked reply path.
type replyTestModel struct {
	llm.Adapter
	reply func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error)
}

func (m replyTestModel) Reply(ctx context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
	return m.reply(ctx, req)
}

func replyFactory(model llm.Adapter, replyPath bool) Factory {
	return func(ctx context.Context, _ session.ID) (Runtime, error) {
		runtime, err := factory(model)(ctx, "")
		runtime.ReplyPath = replyPath
		return runtime, err
	}
}

// The forked Reply capability must survive the host's progress wrapper, and
// a plain adapter must read as unsupported rather than silently vanishing.
func TestProgressAdapterReplyDelegation(t *testing.T) {
	s := progressSession()
	want := llm.ReplyResult{Text: "[answer]\nready", FirstTextMS: 12, TotalMS: 34}
	a := s.withProgress(replyTestModel{reply: func(_ context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
		if req.Prompt != "question" {
			t.Errorf("Reply prompt = %q", req.Prompt)
		}
		return want, nil
	}})
	replier, ok := a.(llm.Replier)
	if !ok {
		t.Fatal("progress adapter does not satisfy llm.Replier")
	}
	got, err := replier.Reply(t.Context(), llm.ReplyRequest{Prompt: "question"})
	if err != nil || got.Text != want.Text || got.FirstTextMS != want.FirstTextMS || got.TotalMS != want.TotalMS {
		t.Fatalf("Reply = %+v, %v; want %+v", got, err, want)
	}

	plain := s.withProgress(modelFunc(echo))
	replier, ok = plain.(llm.Replier)
	if !ok {
		t.Fatal("progress adapter over a plain model is not a Replier")
	}
	if _, err := replier.Reply(t.Context(), llm.ReplyRequest{Prompt: "question"}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("plain model Reply error = %v, want ErrUnsupported", err)
	}
}

// The resolved value (Options or Runtime) is what host hands the
// coordinator as Dependencies.ReplyPath, via the Session slot.
func TestReplyPathReachesCoordinatorDependencies(t *testing.T) {
	for _, test := range []struct {
		name    string
		options bool
		runtime bool
		want    bool
	}{
		{name: "neither", want: false},
		{name: "options only", options: true, want: true},
		{name: "runtime only", runtime: true, want: true},
		{name: "both", options: true, runtime: true, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, err := New(t.Context(), Config{Directory: t.TempDir(), Build: replyFactory(modelFunc(echo), test.runtime)})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			s, err := h.Create(t.Context(), Options{ID: "reply-path", ReplyPath: test.options})
			if err != nil {
				t.Fatal(err)
			}
			if s.replyPath != test.want {
				t.Fatalf("resolved replyPath = %v, want %v (options=%v runtime=%v)", s.replyPath, test.want, test.options, test.runtime)
			}
			stop(t, s)
		})
	}
}
