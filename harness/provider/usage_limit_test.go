package provider

import (
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/responsesapi"
)

func TestNormalizeUsageLimitPreservesOnlySafeReset(t *testing.T) {
	until := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	err := normalize(&responsesapi.APIError{StatusCode: 429, Code: "private-code", Param: "private-param", Type: "usage_limit_reached", Message: "limit fixture message", ResetAt: until})
	limited, ok := err.(llm.UsageLimitFailure)
	if !ok {
		t.Fatal("lost usage limit classification", err)
	}
	if at, reached := limited.UsageLimitReset(); !reached || !at.Equal(until) {
		t.Fatal(at, reached)
	}
	// A 4xx keeps its sanitized message (2026-12-07); codes and params never show.
	if strings.Contains(err.Error(), "private") || !strings.Contains(err.Error(), `message="limit fixture message"`) || err.(*Error).RetryableModelFailure() {
		t.Fatal(err)
	}
}
