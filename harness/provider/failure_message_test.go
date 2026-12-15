package provider

import (
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm/responsesapi"
)

// A failed child's reason names the provider's own explanation, as for
// OpenCode Go's region refusal on 2026-12-07.
func TestProviderFailureNamesThe4xxTypeAndMessage(t *testing.T) {
	failure := normalize(&responsesapi.APIError{StatusCode: 400, Type: "invalid_request_error", Message: "This OpenCode Go model is hosted outside Europe and the United States.", Code: "private-code", Param: "private-param"})
	want := `provider: invalid_request stage=http_status status=400 reason=unknown retryable=false type=invalid_request_error message="This OpenCode Go model is hosted outside Europe and the United States."`
	if failure.Error() != want {
		t.Fatalf("failure %q", failure.Error())
	}
	if strings.Contains(failure.Error(), "private") {
		t.Fatal("a code or param leaked")
	}
}
