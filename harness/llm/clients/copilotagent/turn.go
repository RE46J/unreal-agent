package copilotagent

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/clihost"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/tool/observed"
)

// ActivityNotice is the ActivityRecord Kind of a one-line notice about
// something the Copilot CLI did on its own: an MCP server that did not stay
// off, a call on another model than the selected one, instructions it could
// not leave out, a summary or truncation of its own conversation. Reason is
// the line. The turn goes on.
const ActivityNotice = "copilot_notice"

// Copilot bills in AI credits; copilotUsage.totalNanoAiu counts 10^9 per
// credit. harness/usage prints a currency other than USD as "<amount> <name>".
const (
	chargeCurrency   = "AI credits"
	nanoAIUPerCredit = 1e9
)

// defaultRejection answers a permission request when no decision function is
// connected, which a Client never does: Unreal's permission decides, and a
// fixed policy covers a context without a mode (U6, U17, U21).
const defaultRejection = "Unreal Agent does not approve Copilot CLI tool calls on this route yet."

// turn is one Respond: one CLI process, one conversation, one prompt.
type turn struct {
	// ctx ends with the turn; permission decisions, hook gates and answers
	// use it.
	ctx       context.Context
	cancel    context.CancelFunc
	opt       llm.RequestOptions
	model     llm.Model // the selected model
	session   string
	directory string // the workspace, where Unreal's Bash starts
	// decide answers one permission request.
	decide func(context.Context, permissionRequestedData) (approve bool, feedback string)
	// gate answers preToolUse; mcp reports a tool an MCP server provides.
	gate    func(context.Context, toolHookInput, bool) preToolUseOutput
	p       *process
	events  eventQueue
	hooks   hookQueue
	workers sync.WaitGroup // permission answers

	// denied and cliDenied mark a call Unreal refused (its gate or its
	// permission answer) and one the CLI's permission request refused; a
	// shell call the CLI's own rules refused has neither mark. The answer to
	// a permission request is decided on its own goroutine, so deniedMu
	// guards denied. requestCall maps a permission request to its call, for
	// a permission.completed that names only the request.
	deniedMu    sync.Mutex
	denied      map[string]bool
	cliDenied   map[string]bool
	requestCall map[string]string

	// The rest belongs to the goroutine running Respond.
	sending       bool // session.send has returned, so session.idle ends the turn
	idle, aborted bool
	// windowStopped is set when the Host answered a batch with RotateWindow:
	// the turn stops before the CLI's next model call, and only session.abort
	// ends it (stage 2-C).
	windowStopped bool
	failure       error // the first session.error
	output        []llm.Item
	seq           int
	tools         map[string]*toolActivity
	toolOrder     []string
	// batches are the toolRequests of the assistant.messages read so far: the
	// whole of one batch's calls must finish before U22 cuts them, and the
	// CLI sends the next message's batch after this one's results.
	batches      [][]string
	steps        stepStats
	measureFirst bool
	first        *llm.Usage
	firstTaken   bool // the first request's usage went with a response
	lastInput    *int64
	actual       string // the model of the latest call
	// usageSeen is set by the turn's first assistant.usage. A turn with none
	// (a 429 on its first call, a connection that failed, an abort) measured
	// no allowance at all, so it records no month window.
	usageSeen bool
	quota     map[string]quotaSnapshot
	noticed   map[string]bool
	results   *observed.Results
	// turnUsage sums every model call of the turn per model, for the one
	// provider_usage line a failed or aborted turn still records.
	turnUsage map[string]*stepStats
}

// toolActivity is one tool call the CLI ran, from tool.execution_start and
// tool.execution_complete. Stage 2 records them: recorded marks a call whose
// receipt Unreal already has, so one toolCallId is recorded once.
type toolActivity struct {
	id, name, arguments     string
	mcp                     bool // an MCP server provides the tool
	started                 bool // tool.execution_start named it
	done, success           bool
	result                  string
	errorCode, errorMessage string
	executed                string // the arguments the call ran with, after modifiedArgs
	recorded                bool
	// refused marks a shell call the CLI's own rules refused (U22), whose
	// command Unreal runs in its own shell instead; shellHook, shellCommand
	// and cwd are that call's preToolUse, and handed marks a refusal already
	// carried.
	refused      bool
	handed       bool
	shellHook    bool
	shellCommand string
	cwd          string
}

// newTurn builds one turn. decide answers permission requests and gate
// answers preToolUse; either may be nil.
func newTurn(ctx context.Context, opt llm.RequestOptions, model llm.Model, session string, decide func(context.Context, permissionRequestedData) (bool, string), gate func(context.Context, toolHookInput, bool) preToolUseOutput, results *observed.Results) *turn {
	turnCtx, cancel := context.WithCancel(ctx)
	return &turn{ctx: turnCtx, cancel: cancel, opt: opt, model: model, session: session, decide: decide, gate: gate, results: results,
		events: eventQueue{wake: make(chan struct{}, 1)}, hooks: hookQueue{wake: make(chan struct{}, 1)},
		tools: map[string]*toolActivity{}, noticed: map[string]bool{}, turnUsage: map[string]*stepStats{},
		denied: map[string]bool{}, cliDenied: map[string]bool{}, requestCall: map[string]string{}}
}

// stop answers any hook still waiting with an empty answer, then ends
// pending permission decisions and waits for their answers.
func (t *turn) stop() {
	t.answerPendingHooks()
	t.cancel()
	t.workers.Wait()
}

// answerPendingHooks answers the hook requests read so far without output, so
// neither the CLI nor its answering goroutine waits for a turn that ended. An
// answer without output decides nothing.
func (t *turn) answerPendingHooks() {
	for {
		call := t.hooks.take()
		if call == nil {
			return
		}
		call.answer <- hookAnswer{}
	}
}

// fail ends the turn with err, which Respond returns instead of a response.
func (t *turn) fail(err error) {
	if t.failure == nil {
		t.failure = err
	}
	t.cancel()
}

// eventQueue takes the CLI's events from the connection's reading goroutine,
// which must not wait, to the goroutine running Respond, in order.
type eventQueue struct {
	mu     sync.Mutex
	queued []sessionEvent
	wake   chan struct{}
}

func (q *eventQueue) push(e sessionEvent) {
	q.mu.Lock()
	q.queued = append(q.queued, e)
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *eventQueue) take() []sessionEvent {
	q.mu.Lock()
	defer q.mu.Unlock()
	events := q.queued
	q.queued = nil
	return events
}

// hookQueue hands the CLI's hook requests to the goroutine running Respond,
// as eventQueue does for events: the CLI sends a tool's tool.execution_start
// before the hook of its call, and one goroutine answering both keeps that
// order, including the tool name and MCP server the gate needs.
type hookQueue struct {
	mu     sync.Mutex
	queued []*hookCall
	wake   chan struct{}
}

// hookCall is one hooks.invoke waiting for its answer. answer is buffered, so
// handing the answer over never waits.
type hookCall struct {
	params hookParams
	answer chan any // the JSON-RPC result
}

func (q *hookQueue) push(call *hookCall) {
	q.mu.Lock()
	q.queued = append(q.queued, call)
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *hookQueue) take() *hookCall {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.queued) == 0 {
		return nil
	}
	call := q.queued[0]
	q.queued = q.queued[1:]
	return call
}

// notify is the connection's notification handler.
func (t *turn) notify(method string, params jsontext.Value) {
	if method != notificationSessionEvent {
		return
	}
	var p sessionEventParams
	if decodeJSON(params, &p) != nil || p.SessionID != t.session {
		return
	}
	t.events.push(p.Event)
}

// hook answers one request the CLI makes on its own, on the connection's
// goroutine for it. A preToolUse waits for the goroutine running Respond, so
// the tool call it belongs to has been read; so does a postToolUse or a
// postToolUseFailure, whose call is recorded there. Every other hook type of
// this stage answers without output at once, so a hook after the turn's last
// event cannot hold the CLI up. ctx ends with the connection.
func (t *turn) hook(ctx context.Context, method string, params jsontext.Value) (any, error) {
	if method != methodHooksInvoke {
		return nil, methodNotFound(method)
	}
	var p hookParams
	if decodeJSON(params, &p) != nil || p.SessionID != t.session || !toolHookType(p.HookType) {
		return hookAnswer{}, nil
	}
	if t.ctx.Err() != nil {
		return hookAnswer{}, nil // the turn is over: no tool is about to run or just ran
	}
	call := &hookCall{params: p, answer: make(chan any, 1)}
	t.hooks.push(call)
	select {
	case answer := <-call.answer:
		return answer, nil
	case <-t.ctx.Done():
		// The turn ended; an empty answer decides nothing.
		return hookAnswer{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// toolHookType reports the hooks of one tool call, which are the turn's to
// answer: preToolUse decides, the two post hooks record the result.
func toolHookType(hookType string) bool {
	return hookType == hookPreToolUse || hookType == hookPostToolUse || hookType == hookPostToolUseFailure
}

func (t *turn) drain() {
	for _, e := range t.events.take() {
		t.handle(e)
	}
}

// serveHooks answers the hook requests read so far. It takes a hook first and
// drains after, so every event the CLI sent before that hook is handled before
// the hook's gate reads the tool: the connection's reading goroutine pushes an
// event, and the CLI sends a call's tool.execution_start before the hook of
// that call, so the event is queued before the hook is. Draining after the
// take is what makes that hold when both arrive in one batch.
func (t *turn) serveHooks() {
	for {
		call := t.hooks.take()
		if call == nil {
			return
		}
		t.drain()
		call.answer <- t.answerHook(call.params)
	}
}

// answerHook is the answer to one hook of a tool call, run on the goroutine
// that owns the turn. A preToolUse asks Unreal's gate; the two post hooks
// record the call's result, and postHookAnswer builds their answer.
func (t *turn) answerHook(p hookParams) any {
	if p.HookType == hookPreToolUse {
		return t.gateOne(p)
	}
	return t.postHookAnswer(p)
}

// postHookAnswer records one call's result and answers with the input that
// arrived while it ran, as claudeagent's batch does after recording a batch:
// the CLI has no post-batch hook, so each call's postToolUse carries it
// instead, in additionalContext, which stays in the CLI's conversation across
// a resume (cli/NOTES-cli-checks.md §9). A postToolUseFailure gets no input:
// its additionalContext becomes a separate user message, and whether that
// stays after a resume is unchecked, so the input waits for the next
// postToolUse or the next turn.
func (t *turn) postHookAnswer(p hookParams) hookAnswer {
	var in toolHookInput
	if decodeJSON(p.Input, &in) == nil {
		t.recordTool(in.ToolCallID, p.HookType, &in)
	}
	if p.HookType != hookPostToolUse || t.failure != nil {
		return hookAnswer{} // a failed record ends the turn without an answer
	}
	notes, ok := t.steering()
	if !ok || len(notes) == 0 {
		return hookAnswer{}
	}
	return hookAnswer{Output: postToolUseOutput{AdditionalContext: strings.Join(notes, "\n\n")}}
}

// steering hands the inputs queued while the turn ran to the model through
// AfterToolBatch, or Steering when no window is in play: the Host's answer to
// the batch that just finished. It reports false when the turn has nothing to
// ask for: a stopped window leaves the input for the new window's first
// request, and an ended turn asks nothing.
func (t *turn) steering() ([]string, bool) {
	if t.windowStopped || t.ctx.Err() != nil {
		return nil, false
	}
	var batch llm.ToolBatchContinuation
	var err error
	if t.opt.AfterToolBatch != nil {
		var inputTokens int64
		if t.lastInput != nil {
			inputTokens = *t.lastInput
		}
		batch, err = t.opt.AfterToolBatch(t.ctx, inputTokens)
	} else if t.opt.Steering != nil {
		batch.Inputs, err = t.opt.Steering(t.ctx)
	} else {
		return nil, false
	}
	if err != nil {
		t.fail(err)
		return nil, false
	}
	if batch.RotateWindow {
		// The conversation stops here; the notes are not delivered at all.
		t.windowStopped = true
		return nil, false
	}
	return steeringNotes(batch.Inputs), true
}

// steeringNotes writes the queued inputs as the model reads them: the user's
// as claudeagent writes it, a peer's as it is.
func steeringNotes(inputs []llm.BatchInput) []string {
	notes := make([]string, 0, len(inputs))
	for _, input := range inputs {
		if input.Peer {
			notes = append(notes, input.Text)
		} else {
			notes = append(notes, fmt.Sprintf("The user wrote while you were working: %q. Answer the user first, then continue if still appropriate.", input.Text))
		}
	}
	return notes
}

// gateOne is the answer to one preToolUse: Unreal's gate, run on the
// goroutine that owns the turn.
func (t *turn) gateOne(p hookParams) any {
	var in toolHookInput
	if decodeJSON(p.Input, &in) != nil {
		return hookAnswer{}
	}
	mcp := false
	if a := t.tools[in.ToolCallID]; a != nil {
		mcp = a.mcp
	}
	if shellTool(in.ToolName) {
		// U22 runs the command where the CLI would have, from this call's
		// own preToolUse, for a call the CLI's rules refuse later.
		if a := t.tools[in.ToolCallID]; a != nil {
			a.shellHook, a.shellCommand, a.cwd = true, argsFields(in.ToolArgs).Command, in.Cwd
		}
	}
	if in.ToolName == toolBash && t.opt.BeginTools != nil && clihost.SubagentWait(argsFields(in.ToolArgs).Command) {
		// The wait may last minutes, so the Host learns before it starts.
		if err := t.opt.BeginTools(t.ctx, true); err != nil {
			t.fail(err)
		}
	}
	if t.gate == nil {
		return hookAnswer{}
	}
	output := t.gate(t.ctx, in, mcp)
	if output.ModifiedArgs != nil && in.ToolCallID != "" {
		// The call runs with these arguments, so the record keeps them.
		if a := t.tools[in.ToolCallID]; a != nil {
			a.executed = string(output.ModifiedArgs)
		}
	}
	if output.PermissionDecision == "deny" {
		// The CLI reports the refusal with the code denied, and no permission
		// request follows; Unreal made it, so U22 leaves the call alone.
		t.markDenied(in.ToolCallID)
	}
	if output.PermissionDecision == "" && output.PermissionDecisionReason == "" && output.ModifiedArgs == nil {
		return hookAnswer{} // decides nothing: the CLI asks Unreal
	}
	return hookAnswer{Output: output}
}

// wait handles the turn's events until session.idle. When a batch of calls
// holds one the Copilot CLI's own rules refused, it cuts the batch and
// continues the conversation with Unreal's result (U22), all in the same
// Respond; the checks after each drain send the abort as soon as the batch is
// done, before the CLI's next model call. An idle the CLI aborted on its own
// ends the turn as it did: only Unreal's own abort continues it. When ctx ends
// it asks the CLI to abort and returns ctx's error.
func (t *turn) wait(ctx context.Context, abortWait time.Duration) error {
	for {
		if err := t.continueBatch(ctx, abortWait); err != nil {
			return err
		}
		if t.idle {
			return nil
		}
		select {
		case <-t.events.wake:
		case <-t.hooks.wake:
		case <-t.p.conn.closed():
			if err := t.continueBatch(ctx, abortWait); err != nil {
				return err
			}
			if t.idle {
				return nil
			}
			return t.exited()
		case <-ctx.Done():
			t.abort(abortWait)
			return ctx.Err()
		}
	}
}

// continueBatch cuts the CLI at a batch boundary that needs it, all within
// one Respond: a batch of calls the CLI's own rules refused is run in Unreal's
// shell (U22), and a batch the Host answered with RotateWindow is cut without
// sending anything, so nothing more reaches the conversation of the window
// that is ending. A window boundary waits for the whole batch, as U22 does,
// so every call's result is in the CLI's conversation before the abort
// (cli/NOTES-cli-checks.md §10).
func (t *turn) continueBatch(ctx context.Context, abortWait time.Duration) error {
	t.drain()
	t.serveHooks()
	refusals, finished := t.refusedForU22()
	// U22 cuts the batch it found at once, as it did; a window boundary waits
	// until every call read so far is done, so their results stay.
	if len(refusals) == 0 && !(t.windowStopped && finished) {
		return nil
	}
	return t.continueAfterAbort(ctx, abortWait, func() (string, error) { return t.handOff(refusals) })
}

// abort sends session.abort and waits for the aborted idle, both within
// wait; the CLI answered in 4 ms on 2026-12-07.
func (t *turn) abort(wait time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if t.p.call(ctx, methodSessionAbort, sessionRef{SessionID: t.session}, nil) != nil {
		return
	}
	for {
		t.drain()
		t.serveHooks()
		if t.idle {
			return
		}
		select {
		case <-t.events.wake:
		case <-t.hooks.wake:
		case <-t.p.conn.closed():
			return
		case <-ctx.Done():
			return
		}
	}
}

// exited is the failure of a CLI that ended its output before the turn ended.
func (t *turn) exited() error {
	var malformed *Error
	if errors.As(t.p.conn.err(), &malformed) {
		return malformed
	}
	message := t.p.stderrLine()
	if message == "" {
		message = "the Copilot CLI exited before the turn ended"
	}
	return &Error{Code: "subprocess_failure", Message: message}
}

func (t *turn) handle(e sessionEvent) {
	switch e.Type {
	case eventMessageDelta:
		var d messageDeltaData
		if decodeJSON(e.Data, &d) == nil && d.DeltaContent != "" && t.opt.Progress != nil {
			t.opt.Progress(llm.Progress{Attempt: 1, Delta: d.DeltaContent})
		}
	case eventMessage:
		// Reasoning is not recorded; its tokens are in assistant.usage.
		var d messageData
		if decodeJSON(e.Data, &d) != nil {
			break
		}
		if d.ParentToolCallID == "" && len(d.ToolRequests) > 0 {
			// The batches whose calls must all finish before U22 cuts the CLI.
			var batch []string
			for _, request := range d.ToolRequests {
				if request.ToolCallID != "" {
					batch = append(batch, request.ToolCallID)
				}
			}
			t.batches = append(t.batches, batch)
		}
		if d.ParentToolCallID == "" && strings.TrimSpace(d.Content) != "" {
			t.seq++
			t.output = append(t.output, llm.Item{ProviderID: itemPrefix + d.MessageID + "/" + strconv.Itoa(t.seq),
				Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: d.Content}})
		}
	case eventToolStart:
		var d toolStartData
		if decodeJSON(e.Data, &d) == nil && d.ToolCallID != "" {
			a := t.tool(d.ToolCallID)
			a.name, a.arguments = d.ToolName, string(d.Arguments)
			a.mcp, a.started = d.MCPServerName != "", true
		}
	case eventToolComplete:
		var d toolCompleteData
		if decodeJSON(e.Data, &d) == nil && d.ToolCallID != "" {
			a := t.tool(d.ToolCallID)
			a.done, a.success = true, d.Success
			if d.Result != nil {
				a.result = d.Result.Content
			}
			if d.Error != nil {
				a.errorCode, a.errorMessage = d.Error.Code, d.Error.Message
			}
			switch {
			case t.refusedByRules(a, d):
				// U22 runs this call in Unreal's own shell instead, after the
				// batch is cut; it is recorded there.
			default:
				// A call whose post hook never came (Unreal's gate or permission
				// denied it, or the turn ended) is recorded from here.
				t.recordTool(d.ToolCallID, "", nil)
			}
		}
	case eventPermissionCompleted:
		// The CLI's permission request refused the call when the kind is not
		// one of the approvals; U22 leaves that call alone.
		var d permissionCompletedData
		if decodeJSON(e.Data, &d) == nil {
			t.markCLIDenied(t.completedRefusal(d))
		}
	case eventPermissionRequested:
		var d permissionRequestedData
		if decodeJSON(e.Data, &d) == nil && d.RequestID != "" {
			t.answer(d)
		}
	case eventUsage:
		var d usageData
		if decodeJSON(e.Data, &d) == nil {
			t.addUsage(d)
		}
	case eventMCPServersLoaded:
		var d mcpServersLoadedData
		if decodeJSON(e.Data, &d) == nil {
			for _, server := range d.Servers {
				t.mcpServer(server.Name, server.Status)
			}
		}
	case eventMCPServerStatus:
		var d mcpServerStatusData
		if decodeJSON(e.Data, &d) == nil {
			t.mcpServer(d.ServerName, d.Status)
		}
	case eventModelChange:
		// Unreal's own session.model.switchTo has source "sdk".
		var d modelChangeData
		if decodeJSON(e.Data, &d) == nil && d.Source != "sdk" {
			reason := fmt.Sprintf("Copilot CLI がモデルを %s から %s に替えました（source: %s", orUnknown(d.PreviousModel), orUnknown(d.NewModel), orUnknown(d.Source))
			if d.Cause != "" {
				reason += "、cause: " + d.Cause
			}
			t.notice("change:"+d.NewModel, reason+"）")
		}
	case eventCompactionComplete:
		var d compactionCompleteData
		if decodeJSON(e.Data, &d) == nil && d.Success {
			t.notice(contextNoticeKey, "Copilot CLI が会話を自分で要約しました"+sizeNote(d.PreCompactionTokens, d.TokenLimit)+"。"+contextNote)
		}
	case eventTruncation:
		var d truncationData
		if decodeJSON(e.Data, &d) == nil {
			dropped := "古いメッセージを"
			if d.MessagesRemovedDuringTruncation > 0 {
				dropped += " " + strconv.FormatInt(d.MessagesRemovedDuringTruncation, 10) + " 件"
			}
			t.notice(contextNoticeKey, "Copilot CLI が"+dropped+"落としました"+sizeNote(0, d.TokenLimit)+"。"+contextNote)
		}
	case eventError:
		var d errorData
		if decodeJSON(e.Data, &d) == nil && t.failure == nil {
			t.failure = sessionFailure(d)
		}
	case eventIdle:
		// Nothing before session.send returned ends this turn.
		if t.sending {
			var d idleData
			_ = decodeJSON(e.Data, &d)
			t.idle, t.aborted = true, d.Aborted
		}
	}
}

func (t *turn) tool(id string) *toolActivity {
	if a := t.tools[id]; a != nil {
		return a
	}
	a := &toolActivity{id: id}
	t.tools[id] = a
	t.toolOrder = append(t.toolOrder, id)
	return a
}

// answer decides one permission request on its own goroutine, since a
// decision can wait for a person, and answers it once (approve-once or
// reject): the CLI is never told to remember an answer, so a later change of
// Unreal's permission mode still applies.
//
// A request a user's permissionRequest hook already decided is left alone:
// answering it fails, and its permission.completed names only the request
// (cli/logs/h4-user-hooks-discovery.wire.jsonl line 1012), so the call is kept
// here, before that early return, for the refusal it carries. A url request of
// a bash call is approved without asking, because the same call asks again for
// its shell, and one call interrupts the user once (U8).
func (t *turn) answer(request permissionRequestedData) {
	r := request.PermissionRequest
	if r.ToolCallID != "" {
		t.requestCall[request.RequestID] = r.ToolCallID
	}
	if request.ResolvedByHook {
		return
	}
	toolName := ""
	if a := t.tools[r.ToolCallID]; a != nil {
		toolName = a.name
	}
	t.workers.Go(func() {
		result := permissionAnswer{Kind: permissionReject, Feedback: defaultRejection}
		switch {
		case r.Kind == kindURL && toolName == toolBash:
			result = permissionAnswer{Kind: permissionApproveOnce}
		case t.decide != nil:
			approve, feedback := t.decide(t.ctx, request)
			if approve {
				result = permissionAnswer{Kind: permissionApproveOnce}
			} else {
				result = permissionAnswer{Kind: permissionReject, Feedback: feedback}
				// Unreal refused it, so U22 does not run it again.
				t.markDenied(r.ToolCallID)
			}
		}
		t.reply(request.RequestID, result)
	})
}

// reply answers one permission request.
func (t *turn) reply(requestID string, result permissionAnswer) {
	params := permissionAnswerParams{SessionID: t.session, RequestID: requestID, Result: result}
	if err := t.p.call(t.ctx, methodPermissionAnswer, params, nil); err != nil && t.ctx.Err() == nil {
		slog.Warn("answer a Copilot CLI permission request", "error", err)
	}
}

func (t *turn) addUsage(u usageData) {
	t.steps.add(u)
	t.usageSeen = true
	input := u.InputTokens
	t.lastInput = &input
	if u.Model != "" {
		t.actual = u.Model
	}
	// Every call is kept per model for the turn's one provider_usage line, so
	// a failed or aborted turn reports what it spent.
	model := cmp.Or(u.Model, t.actual, t.model.ID)
	totals := t.turnUsage[model]
	if totals == nil {
		totals = &stepStats{}
		t.turnUsage[model] = totals
	}
	totals.add(u)
	if len(u.QuotaSnapshots) > 0 {
		t.quota = u.QuotaSnapshots
	}
	if t.measureFirst && t.first == nil && !t.firstTaken {
		var one stepStats
		one.add(u)
		usage, _ := one.report("")
		t.first = &usage
	}
	switch {
	case u.IsAuto:
		t.notice("auto:"+u.Model, fmt.Sprintf("Copilot CLI が auto でモデル %s を呼びました（選んだモデル: %s）", orUnknown(u.Model), orUnknown(t.model.ID)))
	case u.Model != "" && t.model.ID != "" && !sameModel(u.Model, t.model.ID):
		t.notice("model:"+u.Model, fmt.Sprintf("Copilot CLI が選んだモデル %s ではなく %s を呼びました", t.model.ID, u.Model))
	}
}

func (t *turn) mcpServer(name, status string) {
	if name == "" || status == "disabled" {
		return
	}
	t.notice("mcp:"+name, fmt.Sprintf("Copilot CLI の MCP サーバー %s が止まっていません（%s）", name, orUnknown(status)))
}

// The CLI summarizes or drops messages of its own conversation only when it
// no longer fits the model's window (see compaction); Unreal's window does not
// know. A summary and the truncation after it make one line per turn.
const (
	contextNoticeKey = "context"
	contextNote      = "Unreal の窓と CLI の中の会話がずれています。"
)

// sizeNote is "（12,780 トークン、上限 12,000）" with the numbers the CLI gave.
func sizeNote(tokens, limit int64) string {
	switch {
	case tokens > 0 && limit > 0:
		return "（" + thousands(tokens) + " トークン、上限 " + thousands(limit) + "）"
	case tokens > 0:
		return "（" + thousands(tokens) + " トークン）"
	case limit > 0:
		return "（上限 " + thousands(limit) + " トークン）"
	}
	return ""
}

// thousands writes a positive count with commas: 12780 is "12,780".
func thousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// notice records one line per key and turn.
func (t *turn) notice(key, reason string) {
	if t.noticed[key] {
		return
	}
	t.noticed[key] = true
	t.recordActivity(llm.ActivityRecord{Kind: ActivityNotice, Provider: ProviderID, ID: t.opt.Identity.TurnID, Model: t.model.ID, Reason: reason})
}

func (t *turn) recordActivity(record llm.ActivityRecord) {
	if t.opt.RecordActivity == nil {
		return
	}
	if err := t.opt.RecordActivity(context.WithoutCancel(t.ctx), record); err != nil {
		slog.Warn("record Copilot CLI activity", "error", err)
	}
}

// recordTurnUsage records the turn's model calls per model as one
// provider_usage line each, whatever ended the turn. A turn with a recorded
// response also gets these lines; analysis uses them instead of the
// response's usage when the turn has them (covered), so they replace nothing
// and count nothing twice.
func (t *turn) recordTurnUsage() {
	for _, model := range slices.Sorted(maps.Keys(t.turnUsage)) {
		if model == "" || model == "<synthetic>" {
			continue
		}
		u, _ := t.turnUsage[model].report(model)
		t.recordActivity(llm.ActivityRecord{Kind: "provider_usage", ID: t.opt.Identity.TurnID, Provider: ProviderID, Model: model, EndedAt: time.Now().UTC(), Usage: &u})
	}
}

// recordQuota records the month's allowance the turn's last model call
// reported. A turn whose calls reported usage but not a readable allowance (no
// login, a failed account.getQuota, a shape Unreal does not know) records the
// month as unknown, so the footer says so instead of showing a number nobody
// measured. A turn that reached no model call at all (a 429 on the first call,
// a connection that failed, an abort) measured nothing about the allowance, so
// it records no window and the footer keeps the month's last reading; neither
// the turn nor its tools are held up by either case.
func (t *turn) recordQuota() {
	if !t.usageSeen {
		return
	}
	windows := monthlyAllowance(t.quota)
	if len(windows) == 0 {
		windows = []llm.SubscriptionUsage{{Window: windowMonth, Status: llm.SubscriptionUnknown}}
	}
	t.recordActivity(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: ProviderID, ID: t.opt.Identity.TurnID,
		Model: cmp.Or(t.actual, t.model.ID), Effort: string(t.model.ReasoningEffort), Subscription: windows})
}

// recordConversation records the last model call's input as the size of the
// CLI's conversation.
func (t *turn) recordConversation(ctx context.Context) {
	if t.lastInput == nil || t.opt.RecordConversation == nil {
		return
	}
	record := llm.ConversationRecord{Provider: ProviderID, InputTokens: *t.lastInput, InputKnown: true}
	if err := t.opt.RecordConversation(ctx, record); err != nil {
		slog.Warn("record Copilot CLI conversation context", "session", t.opt.Identity.SessionID, "error", err)
	}
}

// finish is the response for the text and the model calls since the last
// recorded response.
func (t *turn) finish() llm.Response {
	model := cmp.Or(t.actual, t.model.ID)
	response := llm.Response{ID: uuid.New().String(), Model: model, Stop: llm.StopComplete, Output: t.takeOutput(), FirstRequestUsage: t.takeFirst()}
	response.Usage, response.Generation = t.takeSteps().report(model)
	return response
}

func (t *turn) takeOutput() []llm.Item {
	output := t.output
	t.output = nil
	return output
}

// takeSteps hands over the model calls since the last recorded response.
func (t *turn) takeSteps() stepStats {
	steps := t.steps
	t.steps = stepStats{}
	return steps
}

// takeFirst hands over the turn's first model call's usage once: it belongs to
// the turn's first response, whether that is a record or finish.
func (t *turn) takeFirst() *llm.Usage {
	first := t.first
	t.first, t.firstTaken = nil, t.firstTaken || first != nil
	return first
}

// recordTool records one call the CLI ran in Unreal's history and asks the
// Host's rendezvous for its receipt, as claudeagent's batch does for Claude
// Code. hookType is the post hook that reported the result, or "" for a call
// whose post hook never came: Unreal's gate or permission denied it, the CLI's
// own rules refused it, or the turn ended. in is that hook's input.
//
// One toolCallId is recorded once, and only after its tool.execution_start, so
// a call the CLI never reported running has no record.
func (t *turn) recordTool(callID, hookType string, in *toolHookInput) {
	if callID == "" || t.ctx.Err() != nil || t.results == nil || t.opt.Tools == nil {
		return
	}
	a := t.tools[callID]
	if a == nil || !a.started || a.recorded {
		return
	}
	a.recorded = true
	result := observed.Result{Tool: a.name}
	switch hookType {
	case hookPostToolUse:
		if in != nil && in.ToolResult != nil {
			result.Content = in.ToolResult.TextResultForLlm
		}
	case hookPostToolUseFailure:
		if in != nil {
			result.Content, result.IsError = in.Error, true
		}
	default:
		if a.errorMessage != "" {
			result.Content, result.IsError = a.errorMessage, true
		} else {
			result.Content, result.IsError = a.result, !a.success
		}
	}
	arguments := cmp.Or(a.executed, a.arguments)
	if !result.IsError {
		result.WrittenPaths = writtenPaths(a.name, arguments)
	}
	model := cmp.Or(t.actual, t.model.ID)
	record := observed.Arguments{Tool: a.name}
	if value := jsontext.Value(arguments); value.IsValid() {
		record.Input = value
	}
	data, err := json.Marshal(record)
	if err != nil {
		t.fail(fmt.Errorf("record Copilot CLI tool calls: %w", err))
		return
	}
	t.results.Put(callID, result)
	usage, generation := t.takeSteps().report(model)
	response := llm.Response{ID: uuid.New().String(), Model: model, Stop: llm.StopComplete, FirstRequestUsage: t.takeFirst(),
		Output: append(t.takeOutput(), llm.Item{ProviderID: itemPrefix + callID, Type: llm.ItemToolCall,
			Data: llm.ToolCall{CallID: callID, Name: tool.CopilotCLIName, Arguments: string(data)}}),
		Usage: usage, Generation: generation}
	if _, err := t.opt.Tools(t.ctx, response); err != nil {
		t.results.Drop(callID)
		t.fail(fmt.Errorf("record Copilot CLI tool calls: %w", err))
		return
	}
	// The wait for a child is over once its call is recorded, as in
	// claudeagent's batch.
	if t.opt.BeginTools != nil && t.ctx.Err() == nil {
		if err := t.opt.BeginTools(t.ctx, false); err != nil {
			t.fail(err)
		}
	}
}

// writtenPaths is the file a successful edit or create writes, from the
// arguments the call ran with. apply_patch is left out: its arguments carry a
// patch, not one path.
func writtenPaths(name, arguments string) []string {
	if name != toolEdit && name != toolCreate {
		return nil
	}
	var fields toolArgs
	if json.Unmarshal(jsontext.Value(arguments), &fields) != nil || fields.Path == "" {
		return nil
	}
	return []string{fields.Path}
}

// stepStats sums the model calls (assistant.usage) since the last recorded
// response, as claudeagent's stepStats does, so a response recorded per tool
// batch (stage 2) carries only its own calls.
type stepStats struct {
	known                     bool
	input, cached, cacheWrite int64
	output, reasoning         int64
	reasoningUnknown          bool
	nanoAIU                   float64
	chargeUnknown             bool
	micros                    int64
	durationUnknown           bool
	contextTokens             int64 // the last call's input
}

// add counts one call. inputTokens already includes cacheReadTokens (10,748
// with 9,728 read on 2026-12-07); duration is the call's time in ms,
// including the wait for its first token.
func (s *stepStats) add(u usageData) {
	s.known = true
	s.input += u.InputTokens
	s.cached += u.CacheReadTokens
	s.cacheWrite += u.CacheWriteTokens
	s.output += u.OutputTokens
	if u.ReasoningTokens != nil {
		s.reasoning += *u.ReasoningTokens
	} else {
		s.reasoningUnknown = true
	}
	if u.CopilotUsage != nil {
		s.nanoAIU += u.CopilotUsage.TotalNanoAiu
	} else {
		s.chargeUnknown = true
	}
	if u.Duration != nil && *u.Duration > 0 {
		s.micros += int64(math.Round(*u.Duration * 1000))
	} else {
		s.durationUnknown = true
	}
	s.contextTokens = u.InputTokens
}

// report is the usage of the calls and their output rate. The rate is left
// out unless every call reported its duration.
func (s stepStats) report(model string) (llm.Usage, *llm.GenerationStatistics) {
	if !s.known {
		return unknownUsage(), nil
	}
	u := llm.Usage{InputTokens: s.input, CachedInputTokens: s.cached, CacheWriteInputTokens: s.cacheWrite, OutputTokens: s.output, ReasoningTokens: s.reasoning}
	if s.reasoningUnknown {
		u.Unknown = []llm.UsageField{llm.UsageReasoning}
	}
	if !s.chargeUnknown {
		u.Charge = &llm.Charge{Charged: new(s.nanoAIU / nanoAIUPerCredit), Currency: chargeCurrency}
	}
	if s.durationUnknown || s.micros <= 0 {
		return u, nil
	}
	return u, &llm.GenerationStatistics{Model: model, Tokens: llm.ReportedTokens(u), ContextTokens: s.contextTokens, ContextKnown: true, DurationMicros: s.micros, Source: "provider_api"}
}

func unknownUsage() llm.Usage {
	return llm.Usage{Unknown: []llm.UsageField{llm.UsageInput, llm.UsageCachedInput, llm.UsageCacheWriteInput, llm.UsageOutput, llm.UsageReasoning}}
}

// sessionFailure maps session.error (2026-12-07, BYOK: a context length error
// came as query with providerErrorCode context_length_exceeded). How an
// exhausted allowance arrives is unknown, so quota is not singled out.
func sessionFailure(e errorData) error {
	message := strings.TrimSpace(e.Message)
	switch {
	case e.ErrorType == "context_limit" || e.ProviderErrorCode == "context_length_exceeded":
		return &Error{Code: "context_length_exceeded", Message: clip(message, 2000)}
	case e.ErrorType == "authentication":
		return &Error{Code: "external_reauth_required", Message: notSignedIn(message)}
	}
	if e.ErrorType != "" {
		message = e.ErrorType + ": " + message
	}
	return &Error{Code: "turn_failed", Message: clip(message, 2000)}
}

// sameModel compares model ids without a "provider/" prefix (the BYOK form).
func sameModel(a, b string) bool { return a == b || bareModel(a) == bareModel(b) }

func bareModel(id string) string {
	if _, rest, ok := strings.Cut(id, "/"); ok {
		return rest
	}
	return id
}

func orUnknown(s string) string { return cmp.Or(s, "不明") }
