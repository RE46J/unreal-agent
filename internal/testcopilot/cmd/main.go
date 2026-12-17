// A native offline Copilot CLI fixture. It speaks protocol 4 over
// Content-Length framed JSON-RPC on stdio and never uses the network.
package main

import (
	"bufio"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type configuration struct {
	Protocol  int
	SignedOut bool
	// DelayMS stalls the CLI before it answers connect, as a slow start does.
	DelayMS        int
	Catalog        jsontext.Value
	Model          string
	QuotaSnapshots jsontext.Value
	Steps          []step
	Final          string
}

type step struct {
	Tool   string
	Input  jsontext.Value
	Result string
}

const defaultProtocol = 4

// recordDirectory is where the fake CLI keeps calls.jsonl and openings.jsonl:
// the same directory UNREAL_TESTCOPILOT_DIR names.
var recordDirectory string

func main() {
	dir := os.Getenv("UNREAL_TESTCOPILOT_DIR")
	if dir == "" {
		fmt.Fprintln(os.Stderr, "fake: UNREAL_TESTCOPILOT_DIR is not set")
		os.Exit(2)
	}
	recordDirectory = dir
	recordCall(dir)
	config := readConfiguration(dir)
	if config.DelayMS > 0 {
		time.Sleep(time.Duration(config.DelayMS) * time.Millisecond)
	}
	if !run(config) {
		os.Exit(3)
	}
}

// recordCall keeps what the CLI was started with, and only the names of its
// environment variables: never a credential.
func recordCall(dir string) {
	call := map[string]any{"arguments": os.Args[1:]}
	if wd, err := os.Getwd(); err == nil {
		call["directory"] = wd
	}
	var names []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		names = append(names, name)
	}
	call["environment"] = names
	data, _ := json.Marshal(call)
	file, err := os.OpenFile(filepath.Join(dir, "calls.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return
	}
	defer file.Close()
	fmt.Fprintf(file, "%s\n", data)
}

// recordOpening keeps the model and effort one session.create or
// session.resume carried, so a test can check which selection a turn ran on.
// The CLI takes them as request parameters rather than launch arguments.
func recordOpening(dir, method, session, model, effort string) {
	line, err := json.Marshal(map[string]any{"method": method, "sessionId": session, "model": model, "reasoningEffort": effort})
	if err != nil {
		return
	}
	file, err := os.OpenFile(filepath.Join(dir, "openings.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return
	}
	defer file.Close()
	fmt.Fprintf(file, "%s\n", line)
}

func readConfiguration(dir string) configuration {
	data, err := os.ReadFile(filepath.Join(dir, "fake.json"))
	if err != nil {
		return configuration{}
	}
	var c configuration
	if err := json.Unmarshal(data, &c); err != nil {
		fmt.Fprintln(os.Stderr, "fake: configuration:", err)
		os.Exit(2)
	}
	if c.Protocol == 0 {
		c.Protocol = defaultProtocol
	}
	if value := strings.TrimSpace(string(c.Catalog)); value == "" || value == "null" {
		c.Catalog = jsontext.Value(defaultCatalog)
	}
	return c
}

// defaultCatalog is a models.list result with one usable chat model, one
// utility model, one policy-disabled model and the synthetic auto model.
const defaultCatalog = `{"models":[
 {"id":"fake-copilot-1","name":"Fake Copilot 1","vendor":"test","capabilities":{"type":"chat","family":"fake","limits":{"max_prompt_tokens":200000,"max_output_tokens":8000}},"supportedReasoningEfforts":["low","high"],"defaultReasoningEffort":"high"},
 {"id":"fake-copilot-utility","name":"Fake Copilot Utility","vendor":"test","capabilities":{"type":"chat","family":"fake"},"utility":true},
 {"id":"fake-copilot-off","name":"Fake Copilot Off","vendor":"test","capabilities":{"type":"chat","family":"fake"},"policy":{"state":"disabled"}},
 {"id":"auto","name":"Auto","vendor":"test","capabilities":{}}
],"auto":{"defaultTier":"fake-tier","tiers":[{"id":"fake-tier","name":"Fake Tier"}]}}`

// peer is one end of the framed connection.
type peer struct {
	in     *bufio.Reader
	out    io.Writer
	nextID int
	kept   []*message
}

type message struct {
	JSONRPC string         `json:"jsonrpc,omitzero"`
	ID      jsontext.Value `json:"id,omitzero"`
	Method  string         `json:"method,omitzero"`
	Params  jsontext.Value `json:"params,omitzero"`
	Result  jsontext.Value `json:"result,omitzero"`
	Error   *rpcError      `json:"error,omitzero"`
}

func (m *message) isRequest() bool { return m.Method != "" && len(m.ID) > 0 }

type rpcError struct {
	Code    int64  `json:"code"`
	Message string `json:"message"`
}

func (p *peer) send(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	fmt.Fprintf(p.out, "Content-Length: %d\r\n\r\n", len(data))
	_, _ = p.out.Write(data)
}

func (p *peer) reply(m *message, result any) {
	p.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
}

func (p *peer) fail(m *message, code int64, text string) {
	p.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": code, "message": text}})
}

func (p *peer) notify(method string, params any) {
	p.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (p *peer) read() *message {
	length := 0
	for {
		line, err := p.in.ReadString('\n')
		if err != nil {
			return nil
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if name, value, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(name), "Content-Length") {
			length, _ = strconv.Atoi(strings.TrimSpace(value))
		}
	}
	if length <= 0 || length > 64<<20 {
		return nil
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(p.in, body); err != nil {
		return nil
	}
	var m message
	if err := json.Unmarshal(body, &m); err != nil {
		return nil
	}
	return &m
}

func (p *peer) next() *message {
	if len(p.kept) > 0 {
		m := p.kept[0]
		p.kept = p.kept[1:]
		return m
	}
	return p.read()
}

// ask sends a request to Unreal and waits for its answer, keeping anything
// else that arrives for the next read.
func (p *peer) ask(method string, params any) *message {
	p.nextID++
	id := "fake-" + strconv.Itoa(p.nextID)
	p.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	var kept []*message
	defer func() { p.kept = append(p.kept, kept...) }()
	for {
		m := p.next()
		if m == nil {
			return nil
		}
		if m.Method == "" && string(m.ID) == strconv.Quote(id) {
			return m
		}
		kept = append(kept, m)
	}
}

var eventSequence int

func (p *peer) event(session, eventType string, data any) {
	eventSequence++
	p.notify("session.event", map[string]any{"sessionId": session, "event": map[string]any{
		"type": eventType, "data": data, "id": "event-" + strconv.Itoa(eventSequence),
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano), "parentId": nil,
	}})
}

func run(c configuration) bool {
	p := &peer{in: bufio.NewReader(os.Stdin), out: os.Stdout}
	var listed struct {
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	_ = json.Unmarshal(c.Catalog, &listed)
	model := c.Model
	if model == "" && len(listed.Models) > 0 {
		model = listed.Models[0].ID
	}
	for {
		m := p.next()
		if m == nil {
			return true
		}
		if !m.isRequest() {
			continue
		}
		switch m.Method {
		case "connect":
			p.reply(m, map[string]any{"ok": true, "protocolVersion": c.Protocol, "version": "1.0.121", "taskKinds": []string{"agent", "shell", "client"}})
		case "auth.getStatus":
			if c.SignedOut {
				p.reply(m, map[string]any{"isAuthenticated": false, "statusMessage": "Not authenticated"})
				continue
			}
			p.reply(m, map[string]any{"isAuthenticated": true, "authType": "user", "host": "github.com", "login": "fake-user"})
		case "models.list":
			if c.SignedOut {
				p.fail(m, -32603, "Request models.list failed with message: Not authenticated. Please authenticate first.")
				continue
			}
			p.reply(m, c.Catalog)
		case "account.getQuota":
			p.reply(m, map[string]any{"quotaSnapshots": map[string]any{}})
		case "session.create", "session.resume":
			var params struct {
				SessionID       string `json:"sessionId"`
				Model           string `json:"model"`
				ReasoningEffort string `json:"reasoningEffort"`
			}
			_ = json.Unmarshal(m.Params, &params)
			recordOpening(recordDirectory, m.Method, params.SessionID, params.Model, params.ReasoningEffort)
			p.reply(m, map[string]any{"sessionId": params.SessionID, "modelState": map[string]any{"modelId": params.Model}})
		case "session.instructions.getSources":
			p.reply(m, map[string]any{"sources": []any{}})
		case "session.options.update":
			p.reply(m, map[string]any{"success": true, "pluginHookCount": 0})
		case "session.model.switchTo":
			var params struct {
				ModelID string `json:"modelId"`
			}
			_ = json.Unmarshal(m.Params, &params)
			p.reply(m, map[string]any{"modelId": params.ModelID})
		case "session.send":
			var params struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(m.Params, &params)
			p.reply(m, map[string]any{"messageId": "user-message-1"})
			if !playSteps(p, params.SessionID, model, c) {
				return true
			}
		case "session.abort":
			var params struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(m.Params, &params)
			p.reply(m, map[string]any{})
			p.event(params.SessionID, "session.idle", map[string]any{"mode": "interactive"})
		case "runtime.shutdown":
			p.reply(m, nil)
			return true
		default:
			p.fail(m, -32601, "Unhandled method "+m.Method)
			return false
		}
	}
}

// playSteps runs the configured tool calls, asking Unreal to approve each one
// and recording its result, then closes the turn with the final text.
func playSteps(p *peer, session, model string, c configuration) bool {
	for i, s := range c.Steps {
		call := "call-" + strconv.Itoa(i+1)
		if len(s.Input) == 0 {
			s.Input = jsontext.Value(`{}`)
		}
		p.event(session, "assistant.message", map[string]any{"messageId": "m" + strconv.Itoa(i+1), "content": "", "toolRequests": []any{
			map[string]any{"toolCallId": call, "name": s.Tool, "arguments": s.Input}}})
		p.event(session, "tool.execution_start", map[string]any{"toolCallId": call, "toolName": s.Tool, "arguments": s.Input})
		gate := p.ask("hooks.invoke", map[string]any{"sessionId": session, "hookType": "preToolUse", "input": map[string]any{
			"toolCallId": call, "toolName": s.Tool, "toolArgs": s.Input}})
		if gate == nil {
			return false
		}
		if denied(gate.Result) {
			p.event(session, "tool.execution_complete", map[string]any{"toolCallId": call, "success": false, "error": map[string]any{"code": "denied", "message": "denied by hook"}})
			continue
		}
		approved, answered := approve(p, session, call, s)
		if !answered {
			return false
		}
		if !approved {
			continue
		}
		if p.ask("hooks.invoke", map[string]any{"sessionId": session, "hookType": "postToolUse", "input": map[string]any{
			"toolCallId": call, "toolName": s.Tool, "toolArgs": s.Input,
			"toolResult": map[string]any{"textResultForLlm": s.Result, "resultType": "success"}}}) == nil {
			return false
		}
		p.event(session, "tool.execution_complete", map[string]any{"toolCallId": call, "success": true, "result": map[string]any{"content": s.Result}})
		p.event(session, "assistant.usage", usageData(model, 100, 10))
	}
	if strings.TrimSpace(c.Final) != "" {
		p.event(session, "assistant.message", map[string]any{"messageId": "final", "content": c.Final})
	}
	usage := usageData(model, 200, 20)
	if c.QuotaSnapshots.Kind() == '{' {
		usage["quotaSnapshots"] = c.QuotaSnapshots
	}
	p.event(session, "assistant.usage", usage)
	p.event(session, "session.idle", map[string]any{"mode": "interactive"})
	return true
}

func usageData(model string, input, output int64) map[string]any {
	return map[string]any{"model": model, "responseModel": model, "isAuto": false,
		"inputTokens": input, "outputTokens": output, "cacheReadTokens": 0, "cacheWriteTokens": 0,
		"reasoningTokens": 0, "cost": 1.0, "duration": 100, "timeToFirstTokenMs": 50, "initiator": "user",
		"copilotUsage": map[string]any{"totalNanoAiu": 1e9}}
}

// denied reports a preToolUse answer that refused the call.
func denied(result jsontext.Value) bool {
	var answer struct {
		Output struct {
			PermissionDecision string `json:"permissionDecision"`
		} `json:"output"`
	}
	if len(result) == 0 || json.Unmarshal(result, &answer) != nil {
		return false
	}
	return answer.Output.PermissionDecision == "deny"
}

// approve asks Unreal for the call's permission and waits for its answer, as
// the real CLI does after an empty preToolUse answer.
// A rejection ends just this call. An abort or disconnect ends the turn.
func approve(p *peer, session, call string, s step) (approved, answered bool) {
	request := map[string]any{"kind": "shell", "toolCallId": call, "intention": "fake call"}
	switch s.Tool {
	case "bash", "powershell":
		request["fullCommandText"] = stringField(s.Input, "command")
	case "view":
		request["kind"] = "read"
		request["path"] = stringField(s.Input, "path")
	case "edit", "create", "apply_patch":
		request["kind"] = "write"
		request["fileName"] = stringField(s.Input, "path")
	}
	requestID := "request-" + call
	p.event(session, "permission.requested", map[string]any{"requestId": requestID, "permissionRequest": request})
	for {
		m := p.next()
		if m == nil {
			return false, false
		}
		switch m.Method {
		case "session.abort":
			p.reply(m, map[string]any{})
			p.event(session, "session.idle", map[string]any{"mode": "interactive"})
			return false, false
		case "session.permissions.handlePendingPermissionRequest":
			var params struct {
				SessionID string `json:"sessionId"`
				RequestID string `json:"requestId"`
				Result    struct {
					Kind     string `json:"kind"`
					Feedback string `json:"feedback"`
				} `json:"result"`
			}
			if json.Unmarshal(m.Params, &params) != nil || params.SessionID != session || params.RequestID != requestID ||
				(params.Result.Kind != "approve-once" && (params.Result.Kind != "reject" || params.Result.Feedback == "")) {
				p.fail(m, -32602, "invalid permission answer")
				return false, false
			}
			p.reply(m, map[string]any{})
			approved = params.Result.Kind == "approve-once"
			p.event(session, "permission.completed", map[string]any{"requestId": requestID, "toolCallId": call,
				"result": map[string]any{"kind": map[bool]string{true: "approved", false: "denied-interactively-by-user"}[approved]}})
			if !approved {
				p.event(session, "tool.execution_complete", map[string]any{"toolCallId": call, "success": false, "error": map[string]any{"code": "denied", "message": "rejected"}})
			}
			return approved, true
		default:
			if !m.isRequest() {
				continue
			}
			p.fail(m, -32601, "Unhandled method "+m.Method)
			return false, false
		}
	}
}

// stringField is one string field of a tool's arguments.
func stringField(args jsontext.Value, name string) string {
	var fields map[string]jsontext.Value
	if json.Unmarshal(args, &fields) != nil {
		return ""
	}
	var value string
	_ = json.Unmarshal(fields[name], &value)
	return value
}
