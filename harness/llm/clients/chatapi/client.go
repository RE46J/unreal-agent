// Package chatapi is an explicit OpenAI Chat Completions connection. The
// canonical Host executes tools, checks permissions and owns all receipts.
package chatapi

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/responsesapi"
	"github.com/unreallabsai/unreal-agent/harness/primitives"
	"uuid"
)

type Client struct {
	remote   *primitives.RemoteClient
	endpoint string
	token    credential.Secret
	attempts int
}

func New(httpClient *http.Client, base string, token credential.Secret, attempts int) *Client {
	return &Client{primitives.NewRemoteClientWithHTTPClient(httpClient), base + "/chat/completions", token, attempts}
}
func (c *Client) Close() error { return c.remote.Close() }

type function struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
type call struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function function `json:"function"`
}
type message struct {
	Role      llm.Role `json:"role"`
	Content   string   `json:"content"`
	ToolCalls []call   `json:"tool_calls,omitzero"`
	CallID    string   `json:"tool_call_id,omitzero"`
}

func encode(r llm.Request) ([]byte, error) {
	var messages []message
	var calls []call
	results := map[string]string{}
	// Project only complete tool batches. A cross-provider conversation can
	// contain pending calls or orphaned results at a context boundary.
	flush := func() {
		var done []call
		for _, c := range calls {
			if _, ok := results[c.ID]; ok {
				done = append(done, c)
			}
		}
		if len(done) > 0 {
			messages = append(messages, message{Role: llm.RoleAssistant, ToolCalls: done})
			for _, c := range done {
				messages = append(messages, message{Role: "tool", CallID: c.ID, Content: results[c.ID]})
			}
		}
		calls = nil
		clear(results)
	}
	for _, it := range r.Input {
		switch m := it.Data.(type) {
		case llm.Message:
			flush()
			messages = append(messages, message{Role: m.Role, Content: m.Text})
		case llm.ToolCall:
			if !m.Incomplete {
				calls = append(calls, call{m.CallID, "function", function{m.Name, m.Arguments}})
			}
		case llm.ToolResult:
			var parts []string
			for _, p := range m.Output {
				if p.Kind == llm.ToolResultImage {
					parts = append(parts, "[image omitted]")
				} else {
					parts = append(parts, p.Value)
				}
			}
			results[m.CallID] = strings.Join(parts, "\n")
		}
	}
	flush()
	body := map[string]any{"model": r.Model.ID, "messages": messages, "stream": false}
	if r.Model.MaxOutputTokens != nil {
		body["max_tokens"] = *r.Model.MaxOutputTokens
	}
	var tools []any
	for _, t := range r.Tools {
		if t.Type != llm.ToolFunction {
			continue
		}
		tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "description": t.Description, "parameters": t.Parameters}})
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	// Keep tool schemas and message prefixes stable across equivalent calls.
	return json.Marshal(body, json.Deterministic(true))
}

func (c *Client) Respond(ctx context.Context, r llm.Request, _ llm.RequestOptions) (llm.Response, error) {
	body, err := encode(r)
	if err != nil {
		return llm.Response{}, err
	}
	req := primitives.DefaultRemoteRequest("chat-completions", primitives.CorrelationID(uuid.New().String()), c.endpoint)
	req.Method = http.MethodPost
	req.Headers = map[string][]string{"Authorization": {"Bearer " + c.token.Reveal()}, "Content-Type": {"application/json"}}
	req.Body = body
	req.ResponseIdleTimeout = 30 * time.Minute
	req.RetryPolicy.MaxAttempts = c.attempts
	events := make(chan primitives.PrimitiveEvent, 8)
	c.remote.SendRequest(ctx, req, events)
	var raw []byte
	status := 0
	for {
		ev := <-events
		switch ev.Type {
		case primitives.PrimitiveEventRemoteResponseStarted:
			status = ev.Result.(primitives.RemoteResponseStartedResult).StatusCode
			raw = nil
		case primitives.PrimitiveEventRemoteOutput:
			raw = append(raw, ev.Result.(primitives.RemoteOutputResult).Data...)
		case primitives.PrimitiveEventCanceled:
			if ctx.Err() != nil {
				return llm.Response{}, ctx.Err()
			}
			return llm.Response{}, context.Canceled
		case primitives.PrimitiveEventFailed:
			f := ev.Result.(primitives.PrimitiveFailureResult)
			if f.Denial != nil {
				return llm.Response{}, f.Denial
			}
			return llm.Response{}, errors.New("Chat Completions transport failed")
		case primitives.PrimitiveEventRemoteCompleted:
			if status < 200 || status >= 300 {
				var v struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				e := &responsesapi.APIError{StatusCode: status, Message: http.StatusText(status)}
				if json.Unmarshal(raw, &v) == nil && (v.Error.Code == "context_length_exceeded" || v.Error.Code == "context_window_exceeded") {
					e.Code = v.Error.Code
				}
				return llm.Response{}, e
			}
			return decode(raw)
		}
	}
}

func decode(raw []byte) (llm.Response, error) {
	var v struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			Message message `json:"message"`
			Finish  string  `json:"finish_reason"`
		} `json:"choices"`
		Usage jsontext.Value `json:"usage"`
	}
	if json.Unmarshal(raw, &v) != nil || len(v.Choices) == 0 {
		return llm.Response{}, errors.New("invalid Chat Completions response")
	}
	c := v.Choices[0]
	r := llm.Response{ID: v.ID, Model: v.Model, Stop: llm.StopComplete, Usage: usage(v.Usage)}
	if r.ID == "" {
		r.ID = uuid.New().String()
	}
	if llm.IsOutputLimit(c.Finish) {
		r.Stop = llm.StopMaxOutputTokens
	}
	if c.Finish == "content_filter" {
		r.Stop = llm.StopRefused
	}
	if c.Message.Content != "" {
		r.Output = append(r.Output, llm.Item{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: c.Message.Content}})
	}
	seen := map[string]bool{}
	for _, tc := range c.Message.ToolCalls {
		if tc.ID == "" || seen[tc.ID] || tc.Function.Name == "" || tc.Type != "function" {
			return llm.Response{}, errors.New("invalid Chat Completions tool call")
		}
		seen[tc.ID] = true
		r.Output = append(r.Output, llm.Item{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments, Incomplete: r.Stop == llm.StopMaxOutputTokens}})
	}
	if r.Stop == llm.StopComplete && len(r.Output) == 0 {
		return llm.Response{}, errors.New("empty Chat Completions response")
	}
	return r, nil
}

func usage(raw jsontext.Value) llm.Usage {
	var v struct {
		Input  *int64 `json:"prompt_tokens"`
		Output *int64 `json:"completion_tokens"`
		Prompt struct {
			Cached *int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		Completion struct {
			Reasoning *int64 `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	}
	_ = json.Unmarshal(raw, &v)
	u := llm.Usage{Unknown: []llm.UsageField{llm.UsageCacheWriteInput}}
	set := func(dest *int64, x *int64, name llm.UsageField) {
		if x == nil || *x < 0 {
			u.Unknown = append(u.Unknown, name)
		} else {
			*dest = *x
		}
	}
	set(&u.InputTokens, v.Input, llm.UsageInput)
	set(&u.OutputTokens, v.Output, llm.UsageOutput)
	set(&u.CachedInputTokens, v.Prompt.Cached, llm.UsageCachedInput)
	set(&u.ReasoningTokens, v.Completion.Reasoning, llm.UsageReasoning)
	return u
}
