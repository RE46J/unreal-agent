package copilotagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/clihost"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/tool/observed"
)

// Config names the CLI. The Session's runtime fills in the rest per Session.
type Config struct {
	Binary    string          // absolute path of the copilot CLI
	Directory string          `json:"-"` // the workspace; the CLI's working directory
	Environ   func() []string `json:"-"` // nil means os.Environ
	// Subagents lets the model drive the Session's children through the
	// CLI's shell with the Host's own commands (U21). Zero when there are
	// none.
	Subagents clihost.SubagentCLI `json:"-"`
	// Results hands the CLI's reported tool results to the Translator that
	// records them, as claudeagent's does. Required: without it a call the CLI
	// ran would have no receipt.
	Results *observed.Results `json:"-"`
	// Namespace is the Host's Session store. Two instances can each have a
	// Session of the same name; each needs its own Copilot conversation.
	Namespace string `json:"-"`
}

// clientName is how Unreal names itself to the CLI.
const clientName = "unreal-agent"

// excludedTools keep the CLI from running agents of its own (U34) and from
// offering MCP tools at all (U4). The workflow tools could run other work
// inside it. "mcp:*" removes every MCP tool, including those of a server
// Unreal does not know by name (2026-12-07); the server process still starts,
// which disabledMCPServers covers for the built-in names.
var excludedTools = []string{"task", "list_agents", "read_agent", "write_agent", "run_dynamic_workflow", "dynamic_workflows_manage", "mcp:*"}

// disabledMCPServers are the CLI's built-in MCP servers (1.0.121), with their
// case. --disable-builtin-mcps covers only the first four, and a logged-in
// CLI still started github-mcp-server with it (U4). A name the CLI does not
// have is harmless.
var disabledMCPServers = []string{"github-mcp-server", "WorkIQ", "browser-use", "github-copilot-browser", "computer-use", "githubiq"}

// compaction is the CLI's own summarizing, set in this one place. Unreal's
// window changes first, so the CLI should not summarize on its own. Turning
// infiniteSessions off alone does not stop it; with both thresholds at 1 it
// summarizes only a conversation that no longer fits its window (BYOK,
// 2026-12-07). Thresholds of 2 would stop that too, but the CLI then drops
// the overflow silently, and 2 is outside the documented range of 0–1.
var compaction = infiniteSessions{Enabled: false, BackgroundCompactionThreshold: 1, BufferExhaustionThreshold: 1}

// defaultAbortWait bounds session.abort and the aborted session.idle after it.
const defaultAbortWait = 3 * time.Second

// Client runs Copilot CLI turns for one Session's workspace.
type Client struct {
	config Config
	// decide overrides the current turn's permission decision in tests.
	decide    func(ctx context.Context, request permissionRequestedData) (approve bool, feedback string)
	abortWait time.Duration
}

func NewClient(config Config) (*Client, error) {
	if !filepath.IsAbs(config.Binary) {
		return nil, &Error{Code: "cli_missing", Message: "the copilot CLI path must be absolute"}
	}
	if !filepath.IsAbs(config.Directory) {
		return nil, &Error{Code: "invalid_workspace"}
	}
	if config.Results == nil {
		return nil, &Error{Code: "results_required"}
	}
	if config.Environ == nil {
		config.Environ = os.Environ
	}
	// A relative command would never match one the model writes, and an
	// empty Socket means the Host gave this Session no commands at all.
	if !filepath.IsAbs(config.Subagents.SettingsCommand) || !filepath.IsAbs(config.Subagents.Socket) {
		config.Subagents.SettingsCommand = ""
	}
	if !filepath.IsAbs(config.Subagents.ContextCommand) || !filepath.IsAbs(config.Subagents.Socket) {
		config.Subagents.ContextCommand = ""
	}
	if !filepath.IsAbs(config.Subagents.ChildCommand) || !filepath.IsAbs(config.Subagents.Socket) {
		config.Subagents.ChildCommand = ""
	}
	if !filepath.IsAbs(config.Subagents.Binary) || !filepath.IsAbs(config.Subagents.Socket) {
		config.Subagents.Binary, config.Subagents.Templates = "", nil
	}
	return &Client{config: config, abortWait: defaultAbortWait}, nil
}

// The CLI can ask twice for a single shell call. Its toolCallId only
// identifies that call within one turn, so never share the remembered
// approval with another process, including a resumed conversation.
func (c *Client) newApprover() *approver {
	return &approver{cli: clihost.CommandPath(c.config.Subagents), contextCLI: c.config.Subagents.ContextCommand, dir: c.config.Directory}
}

func (c *Client) Close() error { return nil }

// Respond runs one Copilot CLI turn. Each turn is its own process that resumes
// the Session's conversation or starts the next window's conversation.
func (c *Client) Respond(ctx context.Context, request llm.Request, opt llm.RequestOptions) (llm.Response, error) {
	base := sessionUUID(c.config.Namespace, opt.Identity.SessionID)
	// A selection the catalog would never offer never reaches the CLI: no
	// process is started and no conversation is created or resumed.
	if err := checkSessionModel(request.Model.ID); err != nil {
		return llm.Response{}, err
	}
	if opt.Tools == nil {
		return llm.Response{}, &Error{Code: "tool_rendezvous_required"}
	}
	unlock, err := c.lockConversation(ctx, base)
	if err != nil {
		return llm.Response{}, err
	}
	defer unlock()
	if opt.BeginTools != nil {
		if err := opt.BeginTools(ctx, false); err != nil {
			return llm.Response{}, err
		}
	}
	var plan promptPlan
	var session string
	if request.Window != nil {
		session, plan, err = planWindow(ctx, request, opt, base)
		if err != nil {
			return llm.Response{}, err
		}
	} else {
		session, plan = conversationID(base, opt), planPrompt(request.Input)
	}
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	return c.run(ctx, request, opt, session, plan)
}

func (c *Client) run(ctx context.Context, request llm.Request, opt llm.RequestOptions, session string, plan promptPlan) (llm.Response, error) {
	// The roles are resolved once per turn, as claudeagent's run does: the
	// delegation guidance and the CLI's environment are both this turn's.
	subagents := c.config.Subagents.ForTurn(ctx, opt.Identity.SessionID)
	if request.Window == nil {
		// Without a window nothing rotates it, so input goes through Steering.
		opt.AfterToolBatch = nil
	}
	a := c.newApprover()
	decide := c.decide
	if decide == nil {
		decide = a.decide
	}
	t := newTurn(ctx, opt, request.Model, session, decide, a.gate, c.config.Results)
	t.directory = c.config.Directory
	t.measureFirst = request.Window != nil
	env := append(environment(c.config.Environ()), subagents.Environment(opt.Identity.SessionID)...)
	p, err := start(ctx, launch{binary: c.config.Binary, dir: c.config.Directory, env: env, handler: handler{notify: t.notify, request: t.hook}})
	if err != nil {
		t.stop()
		return llm.Response{}, err
	}
	t.p = p
	defer p.close()
	// The turn ends before the process, so the CLI's waiting hooks are
	// answered before close waits for them.
	defer t.stop()
	// A failed, aborted or cancelled turn still reports what its model calls
	// spent.
	defer t.recordTurnUsage()
	prompt, err := c.open(ctx, t, request, plan, subagents)
	if err != nil {
		return llm.Response{}, err
	}
	if err := c.excludeAncestorInstructions(ctx, t); err != nil {
		return llm.Response{}, err
	}
	t.drain() // nothing before the prompt ends the turn
	if err := p.call(ctx, methodSessionSend, sendParams{SessionID: session, Prompt: prompt}, nil); err != nil {
		return llm.Response{}, rpcFailure(ctx, err, "send_failed")
	}
	t.sending = true
	if err := t.wait(ctx, c.abortWait); err != nil {
		return llm.Response{}, err
	}
	if err := ctx.Err(); t.aborted && err != nil {
		return llm.Response{}, err
	}
	// The conversation's size and the allowance are the turn's, whether or
	// not it reaches a model again.
	t.recordConversation(ctx)
	t.recordQuota()
	if t.failure != nil {
		return llm.Response{}, t.failure
	}
	if t.windowStopped {
		// The window ends here: no text and no usage, as claudeagent's run
		// does; the turn's provider_usage lines still report its calls.
		return llm.Response{Stop: llm.StopWindowBoundary}, nil
	}
	if t.aborted {
		return llm.Response{}, &Error{Code: "turn_failed", Message: "the Copilot CLI aborted the turn"}
	}
	return t.finish(), nil
}

// open resumes the conversation the plan expects, or creates it, and returns
// the prompt to send. A conversation the CLI already has is always resumed:
// creating it again in another process starts it over without its history.
// The system prompt is rebuilt for every create and resume, so it names this
// turn's roles and permission mode. Respond refuses a model the catalog would
// not offer before it gets here, so neither call carries one.
func (c *Client) open(ctx context.Context, t *turn, request llm.Request, plan promptPlan, subagents clihost.SubagentCLI) (string, error) {
	options := c.sessionOptions(ctx, t.session, request, subagents)
	var opened sessionResult
	if plan.resume {
		err := t.p.call(ctx, methodSessionResume, options, &opened)
		if err == nil {
			return plan.prompt, c.restoreModel(ctx, t, request.Model, opened.ModelState.ModelID)
		}
		if !missingSession(err) {
			return "", rpcFailure(ctx, err, "session_unavailable")
		}
		// The CLI has no record of it, so a new conversation needs everything.
	}
	if err := t.p.call(ctx, methodSessionCreate, options, &opened); err != nil {
		return "", rpcFailure(ctx, err, "session_unavailable")
	}
	return plan.full, nil
}

// sessionOptions are the session.create and session.resume parameters; the
// model goes with every request, since a resume without it keeps the last one.
func (c *Client) sessionOptions(ctx context.Context, session string, request llm.Request, subagents clihost.SubagentCLI) sessionOptions {
	sessions := compaction
	options := sessionOptions{
		SessionID: session, ClientName: clientName, Model: request.Model.ID, WorkingDirectory: c.config.Directory,
		RequestPermission: true, IncludedBuiltinAgents: []string{}, ExcludedTools: excludedTools,
		SystemMessage: &systemMessage{Mode: "append", Content: appendedPrompt(modeLabel(permission.ControllerFromContext(ctx)), request.Window != nil, subagents)},
		Streaming:     true, DisabledMCPServers: disabledMCPServers, InfiniteSessions: &sessions, Hooks: true,
	}
	if request.Model.ReasoningEffort.Valid() {
		options.ReasoningEffort = string(request.Model.ReasoningEffort.Normalize())
	}
	return options
}

// restoreModel switches a resumed conversation back to the selected model if
// the CLI kept another one. The turn goes on if it cannot.
func (c *Client) restoreModel(ctx context.Context, t *turn, model llm.Model, current string) error {
	if model.ID == "" || sameModel(current, model.ID) {
		return nil
	}
	params := switchModelParams{SessionID: t.session, ModelID: model.ID}
	if model.ReasoningEffort.Valid() {
		params.ReasoningEffort = string(model.ReasoningEffort.Normalize())
	}
	if err := t.p.call(ctx, methodModelSwitchTo, params, nil); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		t.notice("restore:"+model.ID, fmt.Sprintf("Copilot CLI のモデルを %s に戻せませんでした（今は %s）: %s", model.ID, orUnknown(current), clip(err.Error(), 300)))
	}
	return nil
}

// missingSession is the CLI's answer to resuming a conversation it has no
// record of. The code (-32603) is the one of other failures too.
func missingSession(err error) bool {
	var failure *rpcError
	return errors.As(err, &failure) && failure.Code == codeInternalError && strings.Contains(failure.Message, "Session not found")
}

// appendedPrompt is Unreal's addition to the CLI's system prompt: the first
// two lines of claudeagent's (the permission mode and 【要確認】), U22's
// shells, and clihost's delegation guidance for this turn's Session. The
// guidance carries the Host's own commands, which the CLI's shell reaches
// through the environment Unreal gives it. A Session without children gets
// none of it, and the CLI has no ask-user tool in the fields Unreal sends
// (cli/NOTES-cli-checks.md §11), so nothing is said about one. monitor is
// empty: the CLI's own tools cannot wait for Unreal's children.
func appendedPrompt(mode string, windowed bool, subagents clihost.SubagentCLI) string {
	if mode == "" {
		mode = "set by the operator"
	}
	prompt := fmt.Sprintf("You are running inside Unreal Agent. Unreal Agent records this conversation and decides tool approvals with its permission mode (now: %s).\n"+
		"When you ask the user something, start that message with 【要確認】, including in ordinary foreground turns, and write choices as numbered prose. Ask once: Unreal Agent keeps an unanswered 【要確認】 on screen until the user replies, so do not repeat the question in later turns; a background turn that only notes progress ends with one short line and no 【要確認】.\n"+
		"When the Copilot CLI declines a shell command itself, Unreal Agent handles it as an ordinary Bash request under its permission mode. Its result then arrives as a message that starts with %q. Treat that as the command's real result and do not run the command again.", mode, ranPrefix)
	if windowed {
		prompt += "\n\n" + windowNote
	}
	return prompt + clihost.Prompt(subagents, "")
}

// modeLabel is copied from claudeagent/prompt.go.
func modeLabel(controller *permission.Controller) string {
	if controller == nil {
		return ""
	}
	return controller.Snapshot().Mode.Label()
}
