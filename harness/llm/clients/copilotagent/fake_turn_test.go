package copilotagent

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/tool/observed"
)

// The "turn" scenario is a scripted Copilot CLI for Respond. It answers
// session.create, session.resume, session.instructions.getSources,
// session.options.update and session.model.switchTo, and runs the steps in
// fakeStepsEnv after each session.send. It logs each request as
// "<method> <params>" (fakeFiles.calls).
const (
	// fakeStepsEnv names a JSON file of the steps ([]fakeStep).
	fakeStepsEnv = "COPILOTAGENT_STEPS"
	// fakeStoreEnv names a folder that keeps created conversations across
	// processes, as ~/.copilot/session-state does.
	fakeStoreEnv = "COPILOTAGENT_STORE"
	// fakeResumeModelEnv is the modelState.modelId session.resume answers
	// with instead of the requested model.
	fakeResumeModelEnv = "COPILOTAGENT_RESUME_MODEL"
	// fakeResumeErrorEnv is a message session.resume fails with (-32603).
	fakeResumeErrorEnv = "COPILOTAGENT_RESUME_ERROR"
)

// fakeStep is one thing the fake does after session.send: send an event,
// wait for a request and answer it with success, exit, or ask Unreal one hook
// (hooks.invoke) and log its answer.
type fakeStep struct {
	Event string         `json:"event,omitzero"`
	Data  jsontext.Value `json:"data,omitzero"`
	Await string         `json:"await,omitzero"`
	Exit  bool           `json:"exit,omitzero"`
	// Hook is the hookType the fake invokes; HookInput is its input.
	Hook      string         `json:"hook,omitzero"`
	HookInput jsontext.Value `json:"hookInput,omitzero"`
	// Next is the CLI continuing after a session.abort: it answers the next
	// session.send and runs the steps after this one, so one script covers
	// the turn's second prompt (U22).
	Next bool `json:"next,omitzero"`
}

// fakeSources has the shape of the getSources answer for a working directory
// two folders below the git root (instr-c2, 2026-12-07), with made-up text.
var fakeSources = []map[string]any{
	{"id": "model-agents-md", "label": "AGENTS.md", "sourcePath": "AGENTS.md", "content": "root agents", "type": "model", "location": "repository"},
	{"id": "model-claude-md", "label": "CLAUDE.md", "sourcePath": "CLAUDE.md", "content": "root claude", "type": "model", "location": "repository"},
	{"id": "cwd-model-mid-sub-agents-md", "label": "AGENTS.md", "sourcePath": "mid/sub/AGENTS.md", "content": "own agents", "type": "model", "location": "working-directory"},
	{"id": "inherited-mid-agents-md", "label": "AGENTS.md", "sourcePath": "mid/AGENTS.md", "content": "mid agents", "type": "model", "location": "repository"},
	{"id": "user-instructions", "label": "copilot-instructions.md", "sourcePath": "copilot-instructions.md", "content": "user", "type": "model", "location": "user"},
}

func init() {
	fakeScenarios["turn"] = runFakeTurn
	fakeScenarios["old_protocol"] = func(f *fakeCLI) int {
		f.handshake(3)
		return f.serve(nil)
	}
}

func runFakeTurn(f *fakeCLI) int {
	if !f.handshake(protocolVersion) {
		return f.failf("no connect")
	}
	var steps []fakeStep
	if path := os.Getenv(fakeStepsEnv); path != "" {
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, &steps) != nil {
			return f.failf("unreadable steps %s", path)
		}
	}
	store := os.Getenv(fakeStoreEnv)
	for m := f.next(); m != nil; m = f.next() {
		if !m.isRequest() {
			continue
		}
		f.logf("%s %s", m.Method, m.Params)
		var params struct {
			SessionID string `json:"sessionId"`
			Model     string `json:"model"`
			ModelID   string `json:"modelId"`
		}
		_ = f.decode(m, &params)
		switch m.Method {
		case methodSessionCreate:
			if store != "" {
				if err := os.WriteFile(filepath.Join(store, params.SessionID), nil, 0o600); err != nil {
					return f.failf("store: %v", err)
				}
			}
			f.reply(m, map[string]any{"sessionId": params.SessionID, "modelState": map[string]any{"modelId": params.Model}})
		case methodSessionResume:
			message := os.Getenv(fakeResumeErrorEnv)
			if _, err := os.Stat(filepath.Join(store, params.SessionID)); message == "" && (store == "" || err != nil) {
				message = "Request session.resume failed with message: Failed to load session events: Session not found: " + params.SessionID
			}
			if message != "" {
				f.fail(m, codeInternalError, message)
				continue
			}
			f.reply(m, map[string]any{"sessionId": params.SessionID, "createdFromEvents": true,
				"modelState": map[string]any{"modelId": cmp.Or(os.Getenv(fakeResumeModelEnv), params.Model)}})
		case methodInstructions:
			f.reply(m, map[string]any{"sources": fakeSources})
		case methodOptionsUpdate:
			f.reply(m, map[string]any{"success": true, "pluginHookCount": 0})
		case methodModelSwitchTo:
			f.reply(m, map[string]any{"modelId": params.ModelID})
		case methodSessionSend:
			f.reply(m, map[string]any{"messageId": "user-message-1"})
			if !f.runSteps(params.SessionID, steps) {
				return 0
			}
		case methodShutdown:
			f.reply(m, nil)
		default:
			f.fail(m, codeMethodNotFound, "Unhandled method "+m.Method)
		}
	}
	f.logf("eof")
	return 0
}

// runSteps returns false when a step ends the fake.
func (f *fakeCLI) runSteps(session string, steps []fakeStep) bool {
	for _, step := range steps {
		switch {
		case step.Exit:
			f.logf("exit")
			return false
		case step.Event != "":
			var data any = step.Data
			if len(step.Data) == 0 {
				data = map[string]any{}
			}
			f.event(session, step.Event, data)
		case step.Await != "":
			for {
				m := f.next()
				if m == nil {
					f.logf("eof awaiting %s", step.Await)
					return false
				}
				if !m.isRequest() {
					continue
				}
				f.logf("%s %s", m.Method, m.Params)
				if m.Method == step.Await {
					f.reply(m, map[string]any{"success": true})
					break
				}
				f.fail(m, codeMethodNotFound, "unexpected "+m.Method)
			}
		case step.Next:
			// The CLI's next session.send, after Unreal cut the batch with
			// session.abort; the steps after this one are that prompt's.
			m := f.next()
			if m == nil {
				f.logf("eof awaiting the next send")
				return false
			}
			f.logf("%s %s", m.Method, m.Params)
			if m.Method != methodSessionSend {
				f.fail(m, codeMethodNotFound, "unexpected "+m.Method)
				return false
			}
			f.reply(m, map[string]any{"messageId": "user-message-2"})
		case step.Hook != "":
			input := any(map[string]any{})
			if len(step.HookInput) > 0 {
				var decoded any
				if err := json.Unmarshal(step.HookInput, &decoded); err != nil {
					f.failf("hook input: %v", err)
					return false
				}
				input = decoded
			}
			m := f.ask(methodHooksInvoke, map[string]any{"sessionId": session, "hookType": step.Hook, "input": input})
			if m == nil {
				f.logf("eof awaiting hook %s", step.Hook)
				return false
			}
			if m.Error != nil {
				f.logf("hook %s error %s", step.Hook, m.Error.Message)
				break
			}
			f.logf("hook %s %s", step.Hook, m.Result)
		}
	}
	return true
}

// step and await build the steps a test gives the fake.
func step(event string, data any) map[string]any { return map[string]any{"event": event, "data": data} }
func await(method string) map[string]any         { return map[string]any{"await": method} }

// hook invokes one hook from the CLI's side, as `hooks: true` makes it, and
// keeps the answer for the test.
func hook(hookType string, input any) map[string]any {
	return map[string]any{"hook": hookType, "hookInput": input}
}

// usage is assistant.usage data with the fields of the 2026-12-07 records.
func usage(model string, input, cacheRead, output, reasoning int64, durationMs, nanoAIU float64) map[string]any {
	return map[string]any{"model": model, "responseModel": model, "isAuto": false, "inputTokens": input, "outputTokens": output,
		"cacheReadTokens": cacheRead, "cacheWriteTokens": 0, "reasoningTokens": reasoning, "cost": 1.0, "duration": durationMs,
		"timeToFirstTokenMs": durationMs * 0.9, "initiator": "user", "aiCreditsStatus": "complete",
		"copilotUsage": map[string]any{"totalNanoAiu": nanoAIU}}
}

// fakeTurn is a Client whose CLI is the "turn" scenario.
type fakeTurn struct {
	*Client
	files   fakeFiles
	steps   string // the steps file, rewritten by setSteps
	store   string
	results *observed.Results
	host    *fakeTools
}

func newFakeTurn(t *testing.T, steps []map[string]any, env ...string) fakeTurn {
	t.Helper()
	return newFakeTurnConfig(t, steps, nil, env...)
}

// newFakeTurnConfig is newFakeTurn with the client's configuration changed
// before NewClient, for the tests of the Host's commands.
func newFakeTurnConfig(t *testing.T, steps []map[string]any, change func(*Config), env ...string) fakeTurn {
	t.Helper()
	dir := t.TempDir()
	f := fakeTurn{steps: filepath.Join(dir, "steps.json"), store: filepath.Join(dir, "store"), results: observed.NewResults()}
	if err := os.Mkdir(f.store, 0o700); err != nil {
		t.Fatal(err)
	}
	f.host = &fakeTools{results: f.results}
	f.setSteps(t, steps)
	l, files := fakeLaunch(t, "turn", append([]string{fakeStepsEnv + "=" + f.steps, fakeStoreEnv + "=" + f.store}, env...)...)
	config := Config{Binary: l.binary, Directory: l.dir, Environ: func() []string { return l.env }, Results: f.results}
	if change != nil {
		change(&config)
	}
	c, err := NewClient(config)
	if err != nil {
		t.Fatal(err)
	}
	f.Client, f.files = c, files
	return f
}

// fakeTools stands in for the Host's rendezvous: it keeps every response the
// adapter submits and answers each call through the real registry, whose
// Copilot CLI translator turns the reported result into a value receipt. The
// receipt is what the Host would have produced, decoded back from the
// operation's state. A Bash call is one Unreal runs (U22), so it is answered
// with a canned result and nothing runs.
type fakeTools struct {
	results *observed.Results
	mu      sync.Mutex
	turns   []recordedTurn
	// commands are the commands Unreal's Bash was asked to run, in order.
	commands []string
	// bashResult is what Unreal's Bash answers with; "" means "ok".
	bashResult string
	bashFail   bool
}

// recordedTurn is one recorded response and the receipts its calls got.
type recordedTurn struct {
	response llm.Response
	receipts []recordedReceipt
}

// recordedReceipt is the value receipt of one recorded call.
type recordedReceipt struct {
	callID    string
	arguments observed.Arguments
	text      string // the text the model reads
	failed    bool   // ResultFailed
	status    string // the Translator's own error, if any
	isError   bool   // the recorded result says the call failed
	written   []string
}

func (h *fakeTools) rendezvous(ctx context.Context, response llm.Response) ([]llm.ToolOutcome, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	registry := tool.NewRegistry(tool.StaticTranslators{CopilotCLI: observed.NewFor(h.results, "Copilot CLI", tool.CopilotCLIName)}, tool.CopilotCLIName)
	translator := observed.NewFor(h.results, "Copilot CLI", tool.CopilotCLIName)
	recorded := recordedTurn{response: response}
	var outcomes []llm.ToolOutcome
	for _, item := range response.Output {
		call, ok := item.Data.(llm.ToolCall)
		if !ok {
			continue
		}
		if _, ok := registry.Resolve(call.Name); !ok && call.Name != tool.BashName {
			return nil, fmt.Errorf("no translator for %s", call.Name)
		}
		receipt := recordedReceipt{callID: call.CallID}
		if call.Name == tool.BashName {
			// Unreal's Bash (U22): nothing runs, and the canned text is what
			// the model would read.
			var arguments struct {
				Command string `json:"command"`
			}
			_ = json.Unmarshal([]byte(call.Arguments), &arguments)
			h.commands = append(h.commands, arguments.Command)
			text := cmp.Or(h.bashResult, "ok")
			receipt.text, receipt.failed = text, h.bashFail
			recorded.receipts = append(recorded.receipts, receipt)
			outcomes = append(outcomes, llm.ToolOutcome{Result: llm.ToolResult{CallID: call.CallID,
				Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: text}}}, Failed: h.bashFail})
			continue
		}
		_ = json.Unmarshal([]byte(call.Arguments), &receipt.arguments)
		var spec operation.Spec
		status := translator.Translate(submitSpec(func(s operation.Spec) { spec = s }), call)
		receipt.status = status.Error
		if status.Error != "" {
			// A failed call is an error status: the model reads its text, and
			// the Host records a failed receipt with it.
			receipt.text, receipt.failed = status.Error, true
			recorded.receipts = append(recorded.receipts, receipt)
			continue
		}
		current := operation.Operation{ID: operation.ID("op-" + call.CallID), Type: spec.Type, Version: spec.Version, Status: operation.StatusCompleted, State: spec.State}
		ops := []operation.Operation{current}
		result, err := translator.TranslateResult(call.CallID, status, ops)
		if err != nil {
			return nil, err
		}
		receipt.failed = observedFailed(current)
		receipt.text = textOf(result)
		if value, err := operation.DecodeValue(current); err == nil {
			var stored observed.Result
			if json.Unmarshal(value, &stored) == nil {
				receipt.isError, receipt.written = stored.IsError, stored.WrittenPaths
			}
		}
		if receipt.written == nil {
			receipt.written = operation.RecordedWritePaths(current)
		}
		recorded.receipts = append(recorded.receipts, receipt)
		outcomes = append(outcomes, llm.ToolOutcome{Result: result, Failed: receipt.failed})
	}
	h.turns = append(h.turns, recorded)
	return outcomes, nil
}

// submitSpec stands in for the Host's operation submitter.
type submitSpec func(operation.Spec)

func (s submitSpec) Submit(spec operation.Spec) operation.ID { s(spec); return "op" }

func textOf(result llm.ToolResult) string {
	var parts []string
	for _, output := range result.Output {
		if output.Kind == llm.ToolResultText {
			parts = append(parts, output.Value)
		}
	}
	return strings.Join(parts, "\n")
}

// recordedTurns are the responses the Host's rendezvous received.
func (h *fakeTools) recordedTurns() []recordedTurn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.turns)
}

// setSteps gives the next CLI process other steps.
func (f fakeTurn) setSteps(t *testing.T, steps []map[string]any) {
	t.Helper()
	data, err := json.Marshal(steps)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.steps, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// respond runs one Respond, bounded so a broken fake fails the test instead
// of hanging it. Every test takes the Host's rendezvous, so a recorded tool
// call has its receipt as it does in production.
func (f fakeTurn) respond(t *testing.T, request llm.Request, opt llm.RequestOptions) (llm.Response, error) {
	t.Helper()
	return f.respondWith(t, t.Context(), request, opt)
}

// respondWith is respond with the caller's own context, for a test that needs
// the controller and policy the context carries. It adds the Host's
// rendezvous unless the caller gave its own, to test a failing one.
func (f fakeTurn) respondWith(t *testing.T, ctx context.Context, request llm.Request, opt llm.RequestOptions) (llm.Response, error) {
	t.Helper()
	if opt.Tools == nil {
		opt.Tools = f.host.rendezvous
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return f.Respond(ctx, request, opt)
}

type fakeCall struct {
	method string
	params jsontext.Value
}

// calls are the requests the fake CLI processes received, in order, with
// "eof" and "exit" marks.
func (f fakeFiles) calls(t *testing.T) []fakeCall {
	t.Helper()
	var calls []fakeCall
	for _, line := range f.readLog(t) {
		method, params, _ := strings.Cut(line, " ")
		calls = append(calls, fakeCall{method: method, params: jsontext.Value(params)})
	}
	return calls
}

func methodsOf(calls []fakeCall) []string {
	var methods []string
	for _, call := range calls {
		methods = append(methods, call.method)
	}
	return methods
}

func paramsOf(calls []fakeCall) []string {
	var params []string
	for _, call := range calls {
		params = append(params, string(call.params))
	}
	return params
}

func callsTo(calls []fakeCall, method string) []fakeCall {
	var found []fakeCall
	for _, call := range calls {
		if call.method == method {
			found = append(found, call)
		}
	}
	return found
}

// sentPrompt is the prompt of a session.send call.
func sentPrompt(t *testing.T, call fakeCall) string {
	t.Helper()
	var params sendParams
	if err := json.Unmarshal(call.params, &params); err != nil {
		t.Fatal(err)
	}
	return params.Prompt
}

// recorder keeps what Respond records through RequestOptions.
type recorder struct {
	mu            sync.Mutex
	activities    []llm.ActivityRecord
	conversations []llm.ConversationRecord
	bindings      []llm.ConversationBinding
}

func (r *recorder) options(opt llm.RequestOptions) llm.RequestOptions {
	opt.RecordActivity = func(_ context.Context, a llm.ActivityRecord) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.activities = append(r.activities, a)
		return nil
	}
	opt.RecordConversation = func(_ context.Context, c llm.ConversationRecord) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.conversations = append(r.conversations, c)
		return nil
	}
	opt.RecordConversationBinding = func(_ context.Context, b llm.ConversationBinding) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.bindings = append(r.bindings, b)
		return nil
	}
	return opt
}

// notices are the one-line notices, in order.
func (r *recorder) notices() []llm.ActivityRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	var notices []llm.ActivityRecord
	for _, a := range r.activities {
		if a.Kind == ActivityNotice {
			notices = append(notices, a)
		}
	}
	return notices
}

func user(text string) llm.Item {
	return llm.Item{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleUser, Text: text}}
}

func identity() llm.RequestOptions {
	return llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: "session-1", TurnID: "turn-1"}}
}

// selected is the model the tests select: an id from models.list.
var selected = llm.Model{ID: "mai-code-2-flash", ReasoningEffort: llm.ReasoningEffortHigh}

// observedFailed is the failure the Host sees for a recorded call: the value
// operation says the call failed.
func observedFailed(current operation.Operation) bool {
	value, err := operation.DecodeValue(current)
	if err != nil {
		return true
	}
	var stored observed.Result
	return json.Unmarshal(value, &stored) != nil || stored.IsError
}

// translator is the record translator the Host's registry holds, for a test
// that asks what a call's receipt would be.
func (h *fakeTools) translator() *observed.Translator {
	return observed.NewFor(h.results, "Copilot CLI", tool.CopilotCLIName)
}
