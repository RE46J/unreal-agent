package coordinator

import (
	"context"
	"errors"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

type replyFakeAdapter struct {
	*fakeAdapter
}

func (a replyFakeAdapter) Reply(context.Context, llm.ReplyRequest) (llm.ReplyResult, error) {
	return llm.ReplyResult{}, errors.ErrUnsupported
}

// Dependencies.ReplyPath is carried as configured (段A changes no behaviour).
func TestDependenciesReplyPathCarried(t *testing.T) {
	store := emptyFakeStore()
	inputs := newTestInbox(t)
	operations := newFakeOperationManager()
	builder := contextbuilder.NewBuilder()
	registry := tool.NewRegistry(tool.StaticTranslators{})

	off := New(Dependencies{
		SessionID: "session-1", Inbox: inputs, Restored: store.resume, Sessions: store,
		ContextBuilder: builder, LLM: &fakeAdapter{}, Tools: registry, Operations: operations,
	}).(*coordinator)
	if off.dependencies.ReplyPath {
		t.Fatal("ReplyPath on with no configuration")
	}
	on := New(Dependencies{
		SessionID: "session-1", Inbox: inputs, Restored: store.resume, Sessions: store,
		ContextBuilder: builder, LLM: replyFakeAdapter{fakeAdapter: &fakeAdapter{}}, Tools: registry, Operations: operations, ReplyPath: true,
	}).(*coordinator)
	if !on.dependencies.ReplyPath {
		t.Fatal("ReplyPath dropped before the coordinator")
	}
	if _, ok := on.dependencies.LLM.(llm.Replier); !ok {
		t.Fatal("fake Reply adapter does not satisfy llm.Replier")
	}
}
