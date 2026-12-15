package responsesapi

import (
	"errors"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// The responses family has no forked conversation yet: Reply must report
// ErrUnsupported (so the coordinator keeps the input on the working path)
// and must not touch the network.
func TestAdapterReplyUnsupported(t *testing.T) {
	adapter := newTestAdapter(t, "http://127.0.0.1:1/responses")
	replier, ok := adapter.(llm.Replier)
	if !ok {
		t.Fatal("responses adapter does not satisfy llm.Replier")
	}
	result, err := replier.Reply(t.Context(), llm.ReplyRequest{Prompt: "hello"})
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Reply error = %v, want ErrUnsupported", err)
	}
	if result.Text != "" || result.FirstTextMS != 0 || result.TotalMS != 0 || result.Usage.InputTokens != 0 {
		t.Fatalf("Reply result = %+v, want zero", result)
	}
}
