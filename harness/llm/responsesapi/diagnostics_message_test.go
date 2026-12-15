package responsesapi

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// OpenCode Go's 400 for an account whose region setting excludes the model
// (2026-12-07). The failed children showed only reason=unknown.
const regionRefusal = `{"type":"error","error":{"type":"invalid_request_error","message":"This OpenCode Go model is hosted outside Europe and the United States. Select Global at https://opencode.ai/console/wrk_01JX4QZ8K2M7N9P3R5T6V8W0Y2/settings/privacy#regions to use it."}}`

func respondWith(t *testing.T, status int, body string, headers map[string][]string) error {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	client := newTestAdapterWithConfig(t, Config{Endpoint: server.URL, MaxAttempts: new(1), Headers: headers})
	_, err := client.Respond(t.Context(), validRequest(), llm.RequestOptions{})
	return err
}

func TestA4xxDiagnosticKeepsTheProviderTypeAndMessage(t *testing.T) {
	err := respondWith(t, http.StatusBadRequest, regionRefusal, map[string][]string{"Authorization": {"Bearer go-secret-key-for-test"}})
	d, ok := Diagnose(err)
	want := "This OpenCode Go model is hosted outside Europe and the United States. Select Global at https://opencode.ai/console/[redacted]/settings/privacy#regions to use it."
	if !ok || d.Stage != "http_status" || d.Status != http.StatusBadRequest || d.Reason != "unknown" || d.Retryable || d.Type != "invalid_request_error" || d.Message != want {
		t.Fatalf("diagnostic %+v", d)
	}
}

func TestA4xxMessageMasksTheRequestCredentials(t *testing.T) {
	const key, account = "go-secret-key-for-test", "acct-short-1"
	body := `{"error":{"type":"authentication_error","message":"key Bearer go-secret-key-for-test for acct-short-1 sk-abcdefghijklmnopqrstuvwx1234 is not valid (application/json)"}}`
	err := respondWith(t, http.StatusUnauthorized, body, map[string][]string{"Authorization": {"Bearer " + key}, "ChatGPT-Account-ID": {account}, "Content-Type": {"application/json"}})
	d, _ := Diagnose(err)
	if d.Type != "authentication_error" || d.Message != "key [redacted] for [redacted] [redacted] is not valid (application/json)" {
		t.Fatalf("diagnostic %+v", d)
	}
	var api *APIError
	if !errors.As(err, &api) || strings.Contains(api.Message, key) || strings.Contains(err.Error(), key) || strings.Contains(err.Error(), account) {
		t.Fatal("the internal error kept a credential")
	}
}

func TestSafeErrorMessageIsBoundedAndStable(t *testing.T) {
	got := FailureDiagnostic{Stage: "http_status", Status: http.StatusBadRequest, Message: "理由\n\t" + strings.Repeat("あ", 400)}.Safe()
	if utf8.RuneCountInString(got.Message) != maxErrorMessageRunes || !strings.HasPrefix(got.Message, "理由 あ") || !strings.HasSuffix(got.Message, "…") {
		t.Fatalf("message %q", got.Message)
	}
	if again := got.Safe(); again != got {
		t.Fatal("Safe changed a safe diagnostic", again.Message)
	}
	if d := (FailureDiagnostic{Stage: "http_status", Status: http.StatusServiceUnavailable, Type: "server_error", Message: "upstream detail"}).Safe(); d.Type != "" || d.Message != "" {
		t.Fatal("a 5xx body was kept", d)
	}
	if d := (FailureDiagnostic{Stage: "stream_error", Status: http.StatusOK, Type: "server_error", Message: "stream detail"}).Safe(); d.Type != "" || d.Message != "" {
		t.Fatal("a stream error body was kept", d)
	}
	if d := (FailureDiagnostic{Stage: "http_status", Status: http.StatusBadRequest, Type: "type with spaces"}).Safe(); d.Type != "" {
		t.Fatal("an unsafe type was kept", d.Type)
	}
}
