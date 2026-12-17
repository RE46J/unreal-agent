package chatapi

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/responsesapi"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

func TestChatToolRoundTrip(t *testing.T) {
	r, err := decode([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"one","type":"function","function":{"name":"read","arguments":"{}"}},{"id":"two","type":"function","function":{"name":"grep","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`))
	if err != nil || len(r.Output) != 2 || r.Output[1].Data.(llm.ToolCall).CallID != "two" {
		t.Fatal(r, err)
	}
	if !slices.Contains(r.Usage.Unknown, llm.UsageCachedInput) {
		t.Fatal("missing usage treated as measured")
	}
	input := []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleUser, Text: "read"}}}
	input = append(input, r.Output...)
	for _, id := range []string{"two", "one"} {
		input = append(input, llm.Item{Type: llm.ItemToolResult, Data: llm.ToolResult{CallID: id, Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: id}}}})
	}
	raw, err := encode(llm.Request{Input: input, Model: llm.Model{ID: "model"}, Tools: []llm.Tool{{Type: llm.ToolFunction, Name: "read", Parameters: map[string]any{"type": "object"}}}})
	var b struct {
		Messages []message `json:"messages"`
	}
	if err != nil || json.Unmarshal(raw, &b) != nil || len(b.Messages) != 4 || len(b.Messages[1].ToolCalls) != 2 || b.Messages[2].CallID != "one" || b.Messages[3].Content != "two" {
		t.Fatal(string(raw), err)
	}
	if _, err := decode([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"one","type":"function","function":{"name":"read"}},{"id":"one","type":"function","function":{"name":"read"}}]}}]}`)); err == nil {
		t.Fatal("duplicate call ID accepted")
	}
}
func TestChatRespectsPermissionAndRedactsFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintf(w, `{"error":{"code":"auth_error","message":"%s"}}`, r.Header.Get("Authorization"))
	}))
	defer server.Close()
	c := New(server.Client(), server.URL, credential.NewSecret("private-demo"), 1)
	defer c.Close()
	_, err := c.Respond(permission.WithPolicy(t.Context(), permission.DenyAll()), llm.Request{}, llm.RequestOptions{})
	if permission.Failure(err) == nil {
		t.Fatal("request not denied", err)
	}
	_, err = c.Respond(t.Context(), llm.Request{}, llm.RequestOptions{})
	var e *responsesapi.APIError
	if !errors.As(err, &e) || e.StatusCode != 401 || strings.Contains(err.Error(), "private-demo") {
		t.Fatal("unsafe failure handling")
	}
}

func TestChatStableEncoding(t *testing.T) {
	req := llm.Request{
		Model: llm.Model{ID: "test"},
		Input: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleUser, Text: "hello"}}},
		Tools: []llm.Tool{{Type: llm.ToolFunction, Name: "read", Description: "Test tool", Parameters: map[string]any{
			"type": "object", "required": []string{"path"}, "additionalProperties": false,
			"properties": map[string]any{"path": map[string]any{"description": "file", "type": "string"}, "limit": map[string]any{"minimum": 1, "type": "integer"}},
		}}},
	}
	first, err := encode(req)
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		next, err := encode(req)
		if err != nil || !bytes.Equal(first, next) {
			t.Fatalf("unstable request prefix: %v", err)
		}
	}
}
