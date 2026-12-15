package provider

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// replyTestClient is a provider client that can also answer the forked call.
type replyTestClient struct {
	reply  func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error)
	closes int
}

func (c *replyTestClient) Respond(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
	return llm.Response{}, nil
}
func (c *replyTestClient) Reply(ctx context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
	return c.reply(ctx, req)
}
func (c *replyTestClient) Close() error { c.closes++; return nil }

// plainTestClient has no Reply capability at all.
type plainTestClient struct{ closes int }

func (c *plainTestClient) Respond(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
	return llm.Response{}, nil
}
func (c *plainTestClient) Close() error { c.closes++; return nil }

func replyRequest() llm.ReplyRequest {
	return llm.ReplyRequest{
		Request: llm.Request{Model: llm.Model{ID: "fixture"}},
		Options: llm.RequestOptions{CacheKey: "cache-fixture"},
		Prompt:  "question",
	}
}

func replyAdapter(factory Factory) *adapter {
	return &adapter{
		config: BuildConfig{Selection: Selection{
			Model: Model{ID: "fixture"},
			Auth:  credential.Reference{Method: credential.OAuth, Provider: "fixture", ID: "fixture-account"},
		}},
		externalAuth: true,
		factory:      factory,
	}
}

func TestAdapterReplyDelegatesToReplierClient(t *testing.T) {
	client := &replyTestClient{reply: func(_ context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
		if req.Request.Model.ID != "fixture" {
			t.Errorf("Reply request model = %q, want fixture", req.Request.Model.ID)
		}
		if req.Options.CacheKey != "cache-fixture" {
			t.Errorf("Reply options cache key = %q, want cache-fixture", req.Options.CacheKey)
		}
		if req.Prompt != "question" {
			t.Errorf("Reply prompt = %q, want question", req.Prompt)
		}
		return llm.ReplyResult{Text: "answer", FirstTextMS: 3, TotalMS: 7, Usage: llm.Usage{InputTokens: 11, OutputTokens: 5}}, nil
	}}
	a := replyAdapter(func(BuildConfig, credential.Material) (Client, error) { return client, nil })

	got, err := a.Reply(t.Context(), replyRequest())
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "answer" || got.FirstTextMS != 3 || got.TotalMS != 7 || got.Usage.InputTokens != 11 || got.Usage.OutputTokens != 5 {
		t.Fatalf("Reply = %+v", got)
	}
	if client.closes != 1 {
		t.Fatalf("client closes = %d, want 1", client.closes)
	}
}

func TestAdapterReplySetsUsageAuthMethod(t *testing.T) {
	client := &replyTestClient{reply: func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error) {
		return llm.ReplyResult{Text: "answer"}, nil
	}}
	a := replyAdapter(func(BuildConfig, credential.Material) (Client, error) { return client, nil })

	got, err := a.Reply(t.Context(), replyRequest())
	if err != nil {
		t.Fatal(err)
	}
	if want := string(credential.OAuth); got.Usage.AuthMethod != want {
		t.Fatalf("Reply usage AuthMethod = %q, want %q", got.Usage.AuthMethod, want)
	}
}

func TestAdapterReplyUnsupportedWithoutReplierClient(t *testing.T) {
	client := &plainTestClient{}
	a := replyAdapter(func(BuildConfig, credential.Material) (Client, error) { return client, nil })

	if _, err := a.Reply(t.Context(), replyRequest()); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Reply error = %v, want ErrUnsupported", err)
	}
	if client.closes != 1 {
		t.Fatalf("client closes = %d, want 1", client.closes)
	}
}

func TestAdapterReplyPreservesWrappedErrUnsupported(t *testing.T) {
	client := &replyTestClient{reply: func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error) {
		return llm.ReplyResult{}, fmt.Errorf("synthetic fork unavailable: %w", errors.ErrUnsupported)
	}}
	a := replyAdapter(func(BuildConfig, credential.Material) (Client, error) { return client, nil })

	if _, err := a.Reply(t.Context(), replyRequest()); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Reply error = %v, want ErrUnsupported preserved", err)
	}
}

func TestAdapterReplyAfterCloseDoesNotCallClient(t *testing.T) {
	a := replyAdapter(func(BuildConfig, credential.Material) (Client, error) {
		t.Fatal("Reply after Close constructed a client")
		return nil, nil
	})
	a.processes = &processRequests{cancels: make(map[*context.CancelFunc]context.CancelFunc)}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Reply(t.Context(), replyRequest()); err == nil {
		t.Fatal("Reply after Close succeeded, want an error")
	}
}
