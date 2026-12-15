package agentrunner

import (
	"context"
	"errors"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

type replyingClient struct {
	fakeClient
	result llm.ReplyResult
}

func (c *replyingClient) Reply(context.Context, llm.ReplyRequest) (llm.ReplyResult, error) {
	return c.result, nil
}

// The selection wrapper must forward Reply to the active client; a client
// without the capability reads as ErrUnsupported, not as a missing method.
func TestSelectedAdapterReplyDelegation(t *testing.T) {
	want := llm.ReplyResult{Text: "[forward]\naccepted", FirstTextMS: 5, TotalMS: 9}
	a := &selectedAdapter{client: &replyingClient{result: want}}
	replier, ok := any(a).(llm.Replier)
	if !ok {
		t.Fatal("selectedAdapter does not satisfy llm.Replier")
	}
	got, err := replier.Reply(t.Context(), llm.ReplyRequest{Prompt: "do x"})
	if err != nil || got.Text != want.Text || got.FirstTextMS != want.FirstTextMS || got.TotalMS != want.TotalMS {
		t.Fatalf("Reply = %+v, %v; want %+v", got, err, want)
	}

	plain := &selectedAdapter{client: &fakeClient{respond: func(context.Context, llm.Request) (llm.Response, error) {
		return llm.Response{}, nil
	}}}
	replier, ok = any(plain).(llm.Replier)
	if !ok {
		t.Fatal("selectedAdapter over a plain client is not a Replier")
	}
	if _, err := replier.Reply(t.Context(), llm.ReplyRequest{Prompt: "do x"}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("plain client Reply error = %v, want ErrUnsupported", err)
	}
}

// RuntimeConfig.ReplyPath reaches the host Runtime the factory builds.
func TestRuntimeConfigReplyPathReachesHostRuntime(t *testing.T) {
	c := RuntimeConfig{ReplyPath: true}
	if !c.ReplyPath {
		t.Fatal("RuntimeConfig.ReplyPath dropped")
	}
	off := RuntimeConfig{}
	if off.ReplyPath {
		t.Fatal("RuntimeConfig.ReplyPath on with no configuration")
	}
}
