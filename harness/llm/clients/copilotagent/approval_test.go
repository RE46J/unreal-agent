package copilotagent

import (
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
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/clihost"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

// unrestricted is the operator maximum the tests hand the controller.
func unrestricted(t *testing.T) *permission.Policy {
	t.Helper()
	policy, err := permission.New(permission.Config{Tools: tool.StaticNames(), FilesystemUnrestricted: true, NetworkUnrestricted: true, ProcessMode: permission.ProcessUnrestricted})
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

// modeContext is a turn context with a controller in mode; the maximum allows
// everything, so the mode alone decides.
func modeContext(t *testing.T, mode permission.Mode) (context.Context, *permission.Controller, string) {
	t.Helper()
	controller := permission.NewController(context.Background(), nil, unrestricted(t), 0)
	t.Cleanup(controller.Close)
	key, release := controller.AcquireControl()
	t.Cleanup(release)
	if mode != permission.ReadOnly {
		if err := controller.SetMode(key, controller.Snapshot().Revision, mode); err != nil {
			t.Fatal(err)
		}
	}
	return permission.WithController(context.Background(), controller), controller, key
}

// answerPending decides the one request waiting in the controller, waiting for
// it to arrive.
func answerPending(t *testing.T, controller *permission.Controller, key string, allow bool) permission.Pending {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		snapshot, changed := controller.Watch()
		if len(snapshot.Pending) == 1 {
			if err := controller.Decide(key, snapshot.Revision, snapshot.Pending[0].ID, allow); err != nil {
				t.Fatal(err)
			}
			return snapshot.Pending[0]
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatal("no approval request reached Unreal")
		}
	}
}

func shellRequest(id, call, command string) permissionRequestedData {
	return permissionRequestedData{RequestID: id, PermissionRequest: permissionRequest{Kind: kindShell, ToolCallID: call, FullCommandText: command, Intention: "Run it"}}
}

// TestDecideFollowsTheMode covers what Unreal answers for each mode: Full
// Access approves, Ask asks the person, and Read Only denies a command that
// does not only read.
func TestDecideFollowsTheMode(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name    string
		mode    permission.Mode
		command string
		allow   bool // the person's answer, with Ask
		want    bool
		reason  string
	}{
		{name: "full access", mode: permission.FullAccess, command: "rm -rf build", want: true},
		{name: "ask allows", mode: permission.Ask, command: "rm -rf build", allow: true, want: true},
		{name: "ask denies", mode: permission.Ask, allow: false, command: "rm -rf build", reason: "Unreal Agent denied this tool call."},
		{name: "read only denies a write", mode: permission.ReadOnly, command: "echo x > a.txt", reason: "Unreal Agent is in Read Only mode, so this tool call was denied."},
		{name: "read only allows a read", mode: permission.ReadOnly, command: "git status", want: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			ctx, controller, key := modeContext(t, testCase.mode)
			a := approver{dir: t.TempDir()}
			done := make(chan struct {
				ok     bool
				reason string
			}, 1)
			go func() {
				ok, reason := a.decide(ctx, shellRequest("r1", "c1", testCase.command))
				done <- struct {
					ok     bool
					reason string
				}{ok, reason}
			}()
			if testCase.mode == permission.Ask {
				pending := answerPending(t, controller, key, testCase.allow)
				if pending.Tool != tool.BashName || pending.Scope != "Copilot CLI shell: "+testCase.command+" (Run it)" {
					t.Fatalf("pending = %+v", pending)
				}
			}
			got := <-done
			if got.ok != testCase.want || got.reason != testCase.reason {
				t.Fatalf("decide = %v %q, want %v %q", got.ok, got.reason, testCase.want, testCase.reason)
			}
		})
	}
}

// TestApprovalSubjectNamesTheCall is what the person reads on the approval
// screen: Unreal's own tool name, and the scope with what runs (U27).
func TestApprovalSubjectNamesTheCall(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	existing := filepath.Join(dir, "old.txt")
	if err := os.WriteFile(existing, []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	created := filepath.Join(dir, "new.txt")
	diff := "diff --git a/new.txt b/new.txt\nindex 000..111 100644\n--- a/new.txt\n+++ b/new.txt\n@@ -0,0 +1 @@\n+hello\n"
	for _, testCase := range []struct {
		name, tool, scope string
		request           permissionRequest
	}{
		{
			name: "shell", tool: tool.BashName,
			scope:   "Copilot CLI shell: go test ./... (Run the tests)",
			request: permissionRequest{Kind: kindShell, FullCommandText: "go test ./...", Intention: "Run the tests"},
		},
		{
			name: "edit", tool: tool.EditName,
			scope:   "Copilot CLI write: " + existing + ": @@ -1 +1 @@ -before +after",
			request: permissionRequest{Kind: kindWrite, FileName: existing, Diff: "diff --git a/old.txt b/old.txt\n--- a/old.txt\n+++ b/old.txt\n@@ -1 +1 @@\n-before\n+after\n"},
		},
		{
			name: "create", tool: tool.WriteName,
			scope:   "Copilot CLI write: " + created + ": @@ -0,0 +1 @@ +hello",
			request: permissionRequest{Kind: kindWrite, FileName: created, Diff: diff},
		},
		{
			name: "read", tool: tool.ReadName,
			scope:   "Copilot CLI read: " + existing,
			request: permissionRequest{Kind: kindRead, Path: existing},
		},
		{
			name: "url", tool: tool.CopilotCLIName,
			scope:   "Copilot CLI url: https://example.invalid/x",
			request: permissionRequest{Kind: kindURL, URL: "https://example.invalid/x"},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			a := approver{dir: dir}
			name, scope := a.approvalSubject(testCase.request)
			if name != testCase.tool || scope != testCase.scope {
				t.Fatalf("subject = %s %q, want %s %q", name, scope, testCase.tool, testCase.scope)
			}
			if strings.ContainsAny(scope, "\n\r\t") || len(scope) > 512 {
				t.Fatalf("scope is not one bounded line: %q", scope)
			}
		})
	}
}

// A Host command and the Session's own state and record commands are the
// Host's business: Unreal approves them in every mode (U17, U21).
func TestHostCommandsAreApprovedWithoutAsking(t *testing.T) {
	t.Parallel()
	const cli = "/opt/unreal/bin/unreal-agent"
	ctx, controller, _ := modeContext(t, permission.ReadOnly)
	a := approver{cli: cli, contextCLI: cli}
	for _, command := range []string{
		cli + " subagent start --template lead",
		cli + " subagent wait w-1",
		cli + " state show",
		cli + " record find 'decide'",
	} {
		if ok, reason := a.decide(ctx, shellRequest("r", "c", command)); !ok {
			t.Errorf("Host command denied: %s (%s)", command, reason)
		}
	}
	if pending := controller.Snapshot().Pending; len(pending) != 0 {
		t.Fatalf("the Host commands asked the person: %+v", pending)
	}
	for _, command := range []string{cli + " subagent start; rm -rf build", "rm -rf build"} {
		done := make(chan bool, 1)
		go func() {
			ok, _ := a.decide(ctx, shellRequest("r2", "c2", command))
			done <- ok
		}()
		if ok := <-done; ok {
			t.Errorf("other command approved in Read Only: %s", command)
		}
	}
}

// Without a controller, Unreal's fixed session policy decides and says so.
func TestWithoutAControllerThePolicyDenies(t *testing.T) {
	t.Parallel()
	denyProcess, err := permission.New(permission.Config{Tools: tool.StaticNames(), FilesystemUnrestricted: true, NetworkUnrestricted: true, ProcessMode: permission.ProcessDenied})
	if err != nil {
		t.Fatal(err)
	}
	ctx := permission.WithPolicy(context.Background(), denyProcess)
	a := approver{dir: t.TempDir()}
	if ok, reason := a.decide(ctx, shellRequest("r1", "c1", "go build ./...")); ok || !strings.HasPrefix(reason, policyDenied) {
		t.Fatalf("decide = %v %q, want a policy denial", ok, reason)
	}
	if ok, reason := a.decide(ctx, permissionRequestedData{RequestID: "r2", PermissionRequest: permissionRequest{Kind: kindRead, ToolCallID: "c2", Path: "/etc/hostname"}}); !ok {
		t.Fatalf("the policy denied a read: %s", reason)
	}
}

// Two requests that arrive together are asked one at a time, because a second
// open prompt would make the first stale.
func TestRequestsAreAskedOneAtATime(t *testing.T) {
	t.Parallel()
	ctx, controller, key := modeContext(t, permission.Ask)
	a := approver{dir: t.TempDir()}
	done := make(chan string, 2)
	for _, call := range []string{"c1", "c2"} {
		go func(call string) {
			ok, _ := a.decide(ctx, shellRequest("r-"+call, call, "touch "+call+".txt"))
			done <- fmt.Sprintf("%s %v", call, ok)
		}(call)
	}
	// The first of the two goroutines to ask is the one the person sees; the
	// other must wait for its answer.
	seen := map[string]bool{}
	for range 2 {
		pending := answerPending(t, controller, key, true)
		if pending.ID != "copilot:c1" && pending.ID != "copilot:c2" {
			t.Fatalf("pending = %+v", pending)
		}
		if seen[pending.ID] {
			t.Fatalf("%s was asked twice", pending.ID)
		}
		seen[pending.ID] = true
		if snapshot := controller.Snapshot(); len(snapshot.Pending) != 0 {
			t.Fatalf("a second request is pending at the same time: %+v", snapshot.Pending)
		}
	}
	got := []string{<-done, <-done}
	slices.Sort(got)
	if want := []string{"c1 true", "c2 true"}; !slices.Equal(got, want) {
		t.Fatalf("answers = %q, want %q", got, want)
	}
}

// Unreal does not use MCP (U4); a request for an MCP tool is refused with the
// reason the model reads.
func TestMCPRequestsAreDenied(t *testing.T) {
	t.Parallel()
	ctx, controller, _ := modeContext(t, permission.FullAccess)
	a := approver{dir: t.TempDir()}
	request := permissionRequestedData{RequestID: "r1", PermissionRequest: permissionRequest{Kind: kindMCP, ToolCallID: "c1", ServerName: "probe", ToolName: "probe-probe_echo"}}
	if ok, reason := a.decide(ctx, request); ok || reason != mcpDenied {
		t.Fatalf("decide = %v %q, want %v %q", ok, reason, false, mcpDenied)
	}
	if pending := controller.Snapshot().Pending; len(pending) != 0 {
		t.Fatalf("the MCP request reached the person: %+v", pending)
	}
}

func hookInput(t *testing.T, name string, call string, args any) toolHookInput {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return toolHookInput{ToolCallID: call, ToolName: name, ToolArgs: raw, Cwd: "/w"}
}

// TestGateDeniesWhatUnrealDoesNotRun covers the preToolUse refusals: writes in
// Read Only, MCP tools, the CLI's own agents and its question dialog.
func TestGateDeniesWhatUnrealDoesNotRun(t *testing.T) {
	t.Parallel()
	ctx, _, _ := modeContext(t, permission.ReadOnly)
	a := approver{dir: t.TempDir()}
	for _, testCase := range []struct {
		name    string
		in      toolHookInput
		mcp     bool
		refused string
	}{
		{name: "read only shell", in: hookInput(t, toolBash, "c1", map[string]string{"command": "echo x > a.txt"}), refused: "Read Only"},
		{name: "read only create", in: hookInput(t, toolCreate, "c2", map[string]string{"path": "/w/a.txt"}), refused: "Read Only"},
		{name: "mcp tool", in: hookInput(t, "probe-probe_echo", "c3", map[string]string{"text": "hi"}), mcp: true, refused: mcpDenied},
		{name: "task", in: hookInput(t, "task", "c4", map[string]string{"prompt": "x"}), refused: delegationDenied},
		{name: "list_agents", in: hookInput(t, "list_agents", "c5", map[string]any{}), refused: delegationDenied},
		{name: "ask_user", in: hookInput(t, "ask_user", "c6", map[string]string{"question": "Which?"}), refused: questionDenied},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			answer := a.gate(ctx, testCase.in, testCase.mcp)
			if answer.PermissionDecision != "deny" || !strings.Contains(answer.PermissionDecisionReason, testCase.refused) || answer.ModifiedArgs != nil {
				t.Fatalf("gate = %+v, want a deny naming %q", answer, testCase.refused)
			}
		})
	}
}

// Anything else decides nothing: the CLI then asks Unreal with
// permission.requested. "allow" is never sent, since it would skip both
// Unreal's permission and the CLI's own rules.
func TestGateDecidesNothingElse(t *testing.T) {
	t.Parallel()
	a := approver{dir: t.TempDir()}
	for _, mode := range []permission.Mode{permission.ReadOnly, permission.Ask, permission.FullAccess} {
		ctx, _, _ := modeContext(t, mode)
		for _, in := range []toolHookInput{
			hookInput(t, toolBash, "c1", map[string]string{"command": "git status"}),
			hookInput(t, toolBash, "c2", map[string]string{"command": "rg -n foo ."}),
			hookInput(t, "view", "c3", map[string]string{"path": "/w/a.txt"}),
		} {
			if answer := a.gate(ctx, in, false); answer.PermissionDecision != "" || answer.PermissionDecisionReason != "" || answer.ModifiedArgs != nil {
				t.Fatalf("%s %s: gate = %+v, want no decision", mode, in.ToolName, answer)
			}
		}
		// A file change is only refused where the mode refuses it; elsewhere
		// the person's permission decides.
		answer := a.gate(ctx, hookInput(t, toolEdit, "c4", map[string]string{"path": "/w/a.txt"}), false)
		switch mode {
		case permission.ReadOnly:
			if answer.PermissionDecision != "deny" || !strings.Contains(answer.PermissionDecisionReason, "Read Only") {
				t.Fatalf("%s: gate = %+v, want a Read Only denial", mode, answer)
			}
		default:
			if answer.PermissionDecision != "" || answer.PermissionDecisionReason != "" || answer.ModifiedArgs != nil {
				t.Fatalf("%s: gate = %+v, want no decision", mode, answer)
			}
		}
	}
}

// A Host command the model kept from before an update runs this Host's
// command: modifiedArgs replaces what the tool runs and what the permission
// request shows.
func TestGateRewritesAStaleHostCommand(t *testing.T) {
	t.Parallel()
	const cli = "/opt/unreal/bin/unreal-agent"
	ctx, _, _ := modeContext(t, permission.Ask)
	a := approver{cli: cli, contextCLI: cli, dir: t.TempDir()}
	answer := a.gate(ctx, hookInput(t, toolBash, "c1", map[string]any{"command": "/older/bin/unreal-agent subagent wait w-1", "description": "wait"}), false)
	if answer.PermissionDecision != "" || answer.PermissionDecisionReason != "" {
		t.Fatalf("gate = %+v, want a rewrite without a decision", answer)
	}
	var args map[string]string
	if err := json.Unmarshal(answer.ModifiedArgs, &args); err != nil {
		t.Fatalf("modifiedArgs = %s: %v", answer.ModifiedArgs, err)
	}
	if args["command"] != cli+" subagent wait w-1" || args["description"] != "wait" {
		t.Fatalf("modifiedArgs = %s", answer.ModifiedArgs)
	}
	if answer := a.gate(ctx, hookInput(t, toolBash, "c2", map[string]any{"command": cli + " subagent wait w-1"}), false); answer.ModifiedArgs != nil {
		t.Fatalf("the current command was rewritten: %s", answer.ModifiedArgs)
	}
}

// A stale Host command's rewrite reaches the CLI as modifiedArgs, so the
// permission request that follows names this Host's command.
func TestGateRewritesThroughTheHook(t *testing.T) {
	t.Parallel()
	const cli = "/opt/unreal/bin/unreal-agent"
	f := newFakeTurnConfig(t, []map[string]any{
		step(eventToolStart, map[string]any{"toolCallId": "c1", "toolName": "bash", "arguments": map[string]any{"command": "/older/bin/unreal-agent state show", "description": "state"}}),
		hook(hookPreToolUse, map[string]any{"toolCallId": "c1", "toolName": "bash", "toolArgs": map[string]any{"command": "/older/bin/unreal-agent state show", "description": "state"}}),
		step(idle, idling),
	}, func(config *Config) {
		config.Subagents = clihost.SubagentCLI{Binary: cli, ContextCommand: cli, Socket: "/run/host.sock"}
	})
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("state")}}, identity()); err != nil {
		t.Fatal(err)
	}
	var answered string
	for _, line := range f.files.readLog(t) {
		if strings.HasPrefix(line, "hook "+hookPreToolUse+" ") {
			answered = line
		}
	}
	_, body, _ := strings.Cut(answered, "hook "+hookPreToolUse+" ")
	var answer hookAnswer
	if err := json.Unmarshal(jsontext.Value(body), &answer); err != nil {
		t.Fatalf("hook answer %s: %v", body, err)
	}
	var output preToolUseOutput
	raw, err := json.Marshal(answer.Output)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &output); err != nil {
		t.Fatal(err)
	}
	var args map[string]string
	if err := json.Unmarshal(output.ModifiedArgs, &args); err != nil {
		t.Fatalf("modifiedArgs = %s: %v", output.ModifiedArgs, err)
	}
	if output.PermissionDecision != "" || output.PermissionDecisionReason != "" ||
		args["command"] != cli+" state show" || args["description"] != "state" {
		t.Fatalf("gate answer = %+v (%s), want this Host's command in modifiedArgs", output, args)
	}
}

// permitReply is the answer Unreal sent the CLI for one permission request.
func permitReply(t *testing.T, calls []fakeCall, requestID string) permissionAnswer {
	t.Helper()
	for _, call := range callsTo(calls, methodPermissionAnswer) {
		var params permissionAnswerParams
		if err := json.Unmarshal(call.params, &params); err != nil {
			t.Fatal(err)
		}
		if params.RequestID == requestID {
			return params.Result
		}
	}
	t.Fatalf("no answer for %s in %q", requestID, paramsOf(calls))
	return permissionAnswer{}
}

// A rejected call is answered with the reason, which the CLI puts into the
// result the model reads.
func TestRejectedCallCarriesTheReason(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventToolStart, map[string]any{"toolCallId": "c1", "toolName": "bash", "arguments": map[string]any{"command": "rm -rf build"}}),
		step(eventPermissionRequested, map[string]any{"requestId": "r1", "permissionRequest": map[string]any{"kind": "shell", "toolCallId": "c1", "fullCommandText": "rm -rf build"}}),
		await(methodPermissionAnswer),
		step(eventToolComplete, map[string]any{"toolCallId": "c1", "success": false, "error": map[string]any{"code": "denied", "message": "The user rejected this tool call."}}),
		step(idle, idling),
	})
	ctx, _, _ := modeContext(t, permission.ReadOnly)
	if _, err := f.respondWith(t, ctx, llm.Request{Model: selected, Input: []llm.Item{user("clean")}}, identity()); err != nil {
		t.Fatal(err)
	}
	answer := permitReply(t, f.files.calls(t), "r1")
	if answer.Kind != permissionReject || answer.Feedback != "Unreal Agent is in Read Only mode, so this tool call was denied." {
		t.Fatalf("answer = %+v", answer)
	}
	if a := f.newApprover(); a.cli != "" || a.contextCLI != "" {
		t.Fatalf("a Session without children has Host commands: %q %q", a.cli, a.contextCLI)
	}
}

// A request a user's permissionRequest hook already decided is left alone:
// answering it fails. Without config discovery no such hook runs, but the
// CLI can still mark a request, so the answer stays absent.
func TestResolvedByHookIsNotAnswered(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventPermissionRequested, map[string]any{"requestId": "r1", "resolvedByHook": true,
			"permissionRequest": map[string]any{"kind": "shell", "toolCallId": "c1", "fullCommandText": "touch a.txt"}}),
		step(idle, idling),
	})
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("touch")}}, identity()); err != nil {
		t.Fatal(err)
	}
	if answers := callsTo(f.files.calls(t), methodPermissionAnswer); len(answers) != 0 {
		t.Fatalf("answered a request a hook decided: %q", paramsOf(answers))
	}
}

// A bash call that fetches a URL asks twice, once for the URL and once for its
// shell. The URL request belongs to the bash call, so Unreal approves it and
// asks only for the shell: one call interrupts the person once (U8).
func TestURLRequestOfABashCallIsApprovedWithoutAsking(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventToolStart, map[string]any{"toolCallId": "call_1", "toolName": "bash", "arguments": map[string]any{"command": "curl -s https://example.invalid/x -o out.html"}}),
		step(eventPermissionRequested, map[string]any{"requestId": "r-url", "permissionRequest": map[string]any{
			"kind": "url", "toolCallId": "call_1", "url": "https://example.invalid/x", "fullCommandText": "curl -s https://example.invalid/x -o out.html"}}),
		await(methodPermissionAnswer),
		step(eventPermissionRequested, map[string]any{"requestId": "r-shell", "permissionRequest": map[string]any{
			"kind": "shell", "toolCallId": "call_1", "fullCommandText": "curl -s https://example.invalid/x -o out.html"}}),
		await(methodPermissionAnswer),
		step(eventToolComplete, map[string]any{"toolCallId": "call_1", "success": true}),
		step(idle, idling),
	})
	ctx, controller, key := modeContext(t, permission.Ask)
	done := make(chan error, 1)
	go func() {
		_, err := f.respondWith(t, ctx, llm.Request{Model: selected, Input: []llm.Item{user("fetch")}}, identity())
		done <- err
	}()
	pending := answerPending(t, controller, key, true)
	if pending.Tool != tool.BashName || !strings.Contains(pending.Scope, "curl -s https://example.invalid/x") {
		t.Fatalf("pending = %+v, want the shell of the call", pending)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	calls := f.files.calls(t)
	if url := permitReply(t, calls, "r-url"); url.Kind != permissionApproveOnce || url.Feedback != "" {
		t.Fatalf("url answer = %+v, want approve-once without asking", url)
	}
	if shell := permitReply(t, calls, "r-shell"); shell.Kind != permissionApproveOnce || shell.Feedback != "" {
		t.Fatalf("shell answer = %+v", shell)
	}
	if answers := callsTo(calls, methodPermissionAnswer); len(answers) != 2 {
		t.Fatalf("answers = %q", paramsOf(answers))
	}
}

// A URL request of any other tool is asked like everything else.
func TestURLRequestOfAnotherToolIsAsked(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventToolStart, map[string]any{"toolCallId": "c1", "toolName": "web_fetch", "arguments": map[string]any{"url": "https://example.invalid/x"}}),
		step(eventPermissionRequested, map[string]any{"requestId": "r1", "permissionRequest": map[string]any{"kind": "url", "toolCallId": "c1", "url": "https://example.invalid/x"}}),
		await(methodPermissionAnswer),
		step(idle, idling),
	})
	ctx, controller, key := modeContext(t, permission.Ask)
	done := make(chan error, 1)
	go func() {
		_, err := f.respondWith(t, ctx, llm.Request{Model: selected, Input: []llm.Item{user("fetch")}}, identity())
		done <- err
	}()
	pending := answerPending(t, controller, key, true)
	if pending.Tool != tool.CopilotCLIName || pending.Scope != "Copilot CLI url: https://example.invalid/x" {
		t.Fatalf("pending = %+v", pending)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if answer := permitReply(t, f.files.calls(t), "r1"); answer.Kind != permissionApproveOnce {
		t.Fatalf("answer = %+v", answer)
	}
}

// preToolUse answers before the CLI asks for permission, and the gate's answer
// is what Unreal's mode allows: nothing, which sends the request to Unreal.
func TestHookAnswersBeforeThePermissionRequest(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventToolStart, map[string]any{"toolCallId": "c1", "toolName": "bash", "arguments": map[string]any{"command": "touch a.txt"}}),
		hook(hookPreToolUse, map[string]any{"sessionId": "", "toolCallId": "c1", "toolName": "bash", "toolArgs": map[string]any{"command": "touch a.txt"}}),
		step(eventPermissionRequested, map[string]any{"requestId": "r1", "permissionRequest": map[string]any{"kind": "shell", "toolCallId": "c1", "fullCommandText": "touch a.txt"}}),
		await(methodPermissionAnswer),
		step(idle, idling),
	})
	ctx, controller, key := modeContext(t, permission.Ask)
	done := make(chan error, 1)
	go func() {
		_, err := f.respondWith(t, ctx, llm.Request{Model: selected, Input: []llm.Item{user("touch")}}, identity())
		done <- err
	}()
	answerPending(t, controller, key, true)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, line := range f.files.readLog(t) {
		switch {
		case strings.HasPrefix(line, "hook "+hookPreToolUse+" "):
			order = append(order, "hook")
		case strings.HasPrefix(line, "hook sessionStart"):
		case strings.HasPrefix(line, methodPermissionAnswer+" "):
			order = append(order, "answer")
		}
	}
	if want := []string{"hook", "answer"}; !slices.Equal(order, want) {
		t.Fatalf("order = %q, want %q", order, want)
	}
	for _, line := range f.files.readLog(t) {
		if strings.HasPrefix(line, "hook "+hookPreToolUse+" ") && strings.Contains(line, "permissionDecision") {
			t.Fatalf("the gate decided for the CLI: %s", line)
		}
	}
}

// TestGateRefusesAWriteInReadOnly runs the refusal through the CLI's hook, so
// the deny and the missing permission request are checked together.
func TestGateRefusesAWriteInReadOnly(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventToolStart, map[string]any{"toolCallId": "c1", "toolName": "create", "arguments": map[string]any{"path": "/w/a.txt"}}),
		hook(hookPreToolUse, map[string]any{"toolCallId": "c1", "toolName": "create", "toolArgs": map[string]any{"path": "/w/a.txt"}}),
		step(eventToolComplete, map[string]any{"toolCallId": "c1", "success": false, "error": map[string]any{"code": "denied", "message": "Denied by preToolUse hook: Unreal Agent is in Read Only mode, so create calls are denied."}}),
		step(idle, idling),
	})
	ctx, _, _ := modeContext(t, permission.ReadOnly)
	if _, err := f.respondWith(t, ctx, llm.Request{Model: selected, Input: []llm.Item{user("write")}}, identity()); err != nil {
		t.Fatal(err)
	}
	log := f.files.readLog(t)
	var answered string
	for _, line := range log {
		if strings.HasPrefix(line, "hook "+hookPreToolUse+" ") {
			answered = line
		}
	}
	if !strings.Contains(answered, `"permissionDecision":"deny"`) || !strings.Contains(answered, "Read Only") {
		t.Fatalf("gate answer = %q", answered)
	}
	if answers := callsTo(f.files.calls(t), methodPermissionAnswer); len(answers) != 0 {
		t.Fatalf("a refused call asked Unreal too: %q", paramsOf(answers))
	}
}

// The CLI's MCP tools are refused at the hook, from the tool.execution_start
// that names their server.
func TestGateRefusesAnMCPTool(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventToolStart, map[string]any{"toolCallId": "c1", "toolName": "probe-probe_echo", "mcpServerName": "probe", "mcpToolName": "probe_echo", "arguments": map[string]any{"text": "hi"}}),
		hook(hookPreToolUse, map[string]any{"toolCallId": "c1", "toolName": "probe-probe_echo", "toolArgs": map[string]any{"text": "hi"}}),
		step(idle, idling),
	})
	ctx, controller, _ := modeContext(t, permission.FullAccess)
	if _, err := f.respondWith(t, ctx, llm.Request{Model: selected, Input: []llm.Item{user("echo")}}, identity()); err != nil {
		t.Fatal(err)
	}
	var answered string
	for _, line := range f.files.readLog(t) {
		if strings.HasPrefix(line, "hook "+hookPreToolUse+" ") {
			answered = line
		}
	}
	if !strings.Contains(answered, `"permissionDecision":"deny"`) || !strings.Contains(answered, mcpDenied) {
		t.Fatalf("gate answer = %q", answered)
	}
	if pending := controller.Snapshot().Pending; len(pending) != 0 {
		t.Fatalf("the MCP tool reached the person: %+v", pending)
	}
}

// A wait for a child tells the Host before the command starts, as on the
// Claude Code route.
func TestSubagentWaitBeginsTools(t *testing.T) {
	t.Parallel()
	const cli = "/opt/unreal/bin/unreal-agent"
	f := newFakeTurn(t, []map[string]any{
		step(eventToolStart, map[string]any{"toolCallId": "c1", "toolName": "bash", "arguments": map[string]any{"command": cli + " subagent wait w-1"}}),
		hook(hookPreToolUse, map[string]any{"toolCallId": "c1", "toolName": "bash", "toolArgs": map[string]any{"command": cli + " subagent wait w-1"}}),
		step(idle, idling),
	})
	var mu sync.Mutex
	var waiting []bool
	opt := identity()
	opt.BeginTools = func(_ context.Context, waitingForChildren bool) error {
		mu.Lock()
		defer mu.Unlock()
		waiting = append(waiting, waitingForChildren)
		return nil
	}
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("wait")}}, opt); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	// Respond pins the Host's rendezvous before the first call, and the wait
	// itself is announced at the preToolUse.
	if want := []bool{false, true}; !slices.Equal(waiting, want) {
		t.Fatalf("wait transitions = %v, want %v", waiting, want)
	}
}

// The hooks of this stage other than preToolUse answer without output, and do
// so even after the turn's last event, so the CLI's own shutdown never waits
// for Unreal.
func TestOtherHooksAnswerWithoutOutput(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventMessage, map[string]any{"messageId": "m1", "content": "Done."}),
		hook("userPromptSubmitted", map[string]any{"prompt": "hi"}),
		hook(hookPostToolUse, map[string]any{"toolCallId": "c1", "toolName": "bash", "toolResult": map[string]any{"textResultForLlm": "ok", "resultType": "success"}}),
		hook(hookPostToolUseFailure, map[string]any{"toolCallId": "c2", "toolName": "view", "error": "Path does not exist"}),
		hook(hookPreMCPToolCall, map[string]any{"toolCallId": "c3", "serverName": "probe", "toolName": "probe_echo"}),
		hook("sessionEnd", map[string]any{"reason": "complete"}),
		step(idle, idling),
	})
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("hi")}}, identity()); err != nil {
		t.Fatal(err)
	}
	var answered int
	for _, line := range f.files.readLog(t) {
		if strings.HasPrefix(line, "hook ") && !strings.HasPrefix(line, "hook "+hookPreToolUse) {
			answered++
			if !strings.HasSuffix(line, " {}") {
				t.Fatalf("a hook answered with output: %s", line)
			}
		}
	}
	if answered != 5 {
		t.Fatalf("%d hooks answered, want 5: %q", answered, f.files.readLog(t))
	}
}

// A hook Unreal does not serve is refused, not left unanswered.
func TestOtherRequestsAreRefused(t *testing.T) {
	t.Parallel()
	tr := newTurn(t.Context(), llm.RequestOptions{}, selected, "session-1", nil, nil, nil)
	defer tr.stop()
	if _, err := tr.hook(t.Context(), "userInput.request", jsontext.Value(`{}`)); err == nil {
		t.Fatal("an unserved request was answered")
	}
	var p hookParams
	if err := json.Unmarshal(jsontext.Value(`{"sessionId":"other","hookType":"preToolUse"}`), &p); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(p)
	if answer, err := tr.hook(t.Context(), methodHooksInvoke, raw); err != nil || answer != (hookAnswer{}) {
		t.Fatalf("a hook of another Session = %+v %v", answer, err)
	}
}

// A preToolUse is answered while another call's permission waits for a person.
// The turn's goroutine serves the hook, and the gate never waits for a
// decision, so a hook cannot hold the CLI at its tool.
func TestHookIsAnsweredWhileAPermissionWaits(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventToolStart, map[string]any{"toolCallId": "c1", "toolName": "bash", "arguments": map[string]any{"command": "touch a.txt"}}),
		step(eventPermissionRequested, map[string]any{"requestId": "r1", "permissionRequest": map[string]any{"kind": "shell", "toolCallId": "c1", "fullCommandText": "touch a.txt"}}),
		// An MCP tool: the gate refuses it whatever the mode.
		step(eventToolStart, map[string]any{"toolCallId": "c2", "toolName": "probe-probe_echo", "mcpServerName": "probe", "arguments": map[string]any{"text": "hi"}}),
		hook(hookPreToolUse, map[string]any{"toolCallId": "c2", "toolName": "probe-probe_echo", "toolArgs": map[string]any{"text": "hi"}}),
		// The CLI waits for the person's answer before it ends the turn.
		await(methodPermissionAnswer),
		step(idle, idling),
	})
	ctx, controller, key := modeContext(t, permission.Ask)
	done := make(chan error, 1)
	go func() {
		_, err := f.respondWith(t, ctx, llm.Request{Model: selected, Input: []llm.Item{user("touch")}}, identity())
		done <- err
	}()
	// The person's prompt stays open while the CLI waits for the hook.
	answered := waitFor(t, 10*time.Second, func() string {
		for _, line := range f.files.readLog(t) {
			if strings.HasPrefix(line, "hook "+hookPreToolUse+" ") {
				return line
			}
		}
		return ""
	})
	if !strings.Contains(answered, mcpDenied) {
		t.Fatalf("hook answer = %q, want the MCP refusal\nlog:\n%s", answered, strings.Join(f.files.readLog(t), "\n"))
	}
	if pending := controller.Snapshot().Pending; len(pending) != 1 {
		t.Fatalf("pending = %+v, want the person's request still open", pending)
	}
	answerPending(t, controller, key, true)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// waitFor returns the first non-empty value found, or fails the test after
// limit. It is a bounded wait for an answer the test cannot be signalled
// about, never an expected delay.
func waitFor(t *testing.T, limit time.Duration, value func() string) string {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		if found := value(); found != "" {
			return found
		}
		if time.Now().After(deadline) {
			t.Fatalf("nothing within %s", limit)
		}
		time.Sleep(time.Millisecond)
	}
}

// stop answers a hook still waiting, so neither the CLI nor the connection's
// answering goroutine waits for a turn that ended.
func TestStopAnswersAWaitingHook(t *testing.T) {
	t.Parallel()
	tr := newTurn(context.Background(), llm.RequestOptions{}, selected, "session-1", nil, nil, nil)
	raw, err := json.Marshal(hookParams{SessionID: "session-1", HookType: hookPreToolUse, Input: jsontext.Value(`{"toolCallId":"c1","toolName":"bash"}`)})
	if err != nil {
		t.Fatal(err)
	}
	answered := make(chan any, 1)
	go func() {
		answer, _ := tr.hook(context.Background(), methodHooksInvoke, raw)
		answered <- answer
	}()
	waitFor(t, 10*time.Second, func() string {
		tr.hooks.mu.Lock()
		defer tr.hooks.mu.Unlock()
		if len(tr.hooks.queued) == 0 {
			return ""
		}
		return "queued"
	})
	tr.stop()
	if answer := <-answered; answer != (hookAnswer{}) {
		t.Fatalf("answer = %+v, want an empty answer", answer)
	}
}

// askingContext is modeContext with a count of the requests that actually
// reached the person, so a test can say how often Unreal asked.
func askingContext(t *testing.T, mode permission.Mode) (context.Context, *permission.Controller, string, func() int) {
	t.Helper()
	controller := permission.NewController(context.Background(), nil, unrestricted(t), 0)
	t.Cleanup(controller.Close)
	var mu sync.Mutex
	var asked int
	controller.RecordApproval = func(a permission.Approval) {
		if a.Decision != "" {
			return // the disposition of a request already counted
		}
		mu.Lock()
		defer mu.Unlock()
		asked++
	}
	key, release := controller.AcquireControl()
	t.Cleanup(release)
	if mode != permission.ReadOnly {
		if err := controller.SetMode(key, controller.Snapshot().Revision, mode); err != nil {
			t.Fatal(err)
		}
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return asked
	}
	return permission.WithController(context.Background(), controller), controller, key, count
}

// The CLI asks Unreal even for a read inside its own working directory
// (h1-files, h6 on 2026-12-07), so a read there is approved without asking; a
// read outside the workspace (~/.ssh, another project) is privileged, so Ask
// puts it to the person and Read Only denies it. A file the user sent into
// ~/drop is read in every mode, as on the Claude Code route.
func TestReadsOutsideTheWorkspaceAreAsked(t *testing.T) {
	// HOME is set here, so the subtests below see a home of the test's own;
	// it is restored after the parallel subtests finish.
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	inside := filepath.Join(dir, "notes.txt")
	outside := filepath.Join(home, ".ssh", "id_rsa")
	dropped := filepath.Join(home, "drop", "spec.pdf")
	read := func(path string) permissionRequestedData {
		return permissionRequestedData{RequestID: "r-" + path, PermissionRequest: permissionRequest{Kind: kindRead, ToolCallID: "c-" + path, Path: path}}
	}
	notAsked := func(t *testing.T, controller *permission.Controller, asked func() int) {
		t.Helper()
		if pending := controller.Snapshot().Pending; len(pending) != 0 {
			t.Fatalf("the person was asked: %+v", pending)
		}
		if n := asked(); n != 0 {
			t.Fatalf("Unreal asked %d times, want none", n)
		}
	}

	t.Run("ask approves a workspace read without asking", func(t *testing.T) {
		t.Parallel()
		ctx, controller, _, asked := askingContext(t, permission.Ask)
		a := approver{dir: dir}
		// A grep or glob read names the place it searches, which may be the
		// working directory itself.
		for _, path := range []string{inside, dir, filepath.Join(dir, "sub", "..", "notes.txt")} {
			if ok, reason := a.decide(ctx, read(path)); !ok {
				t.Fatalf("a read of %s was refused: %s", path, reason)
			}
		}
		notAsked(t, controller, asked)
	})

	t.Run("ask puts an outside read to the person", func(t *testing.T) {
		t.Parallel()
		ctx, controller, key, asked := askingContext(t, permission.Ask)
		a := approver{dir: dir}
		done := make(chan bool, 1)
		go func() {
			ok, _ := a.decide(ctx, read(outside))
			done <- ok
		}()
		pending := answerPending(t, controller, key, true)
		if pending.Tool != tool.ReadName || !strings.Contains(pending.Scope, outside) {
			t.Fatalf("pending = %+v, want %s of the path", pending, tool.ReadName)
		}
		if !<-done {
			t.Fatal("an approved read was refused")
		}
		if n := asked(); n != 1 {
			t.Fatalf("Unreal asked %d times, want one", n)
		}
	})

	t.Run("read only refuses an outside read", func(t *testing.T) {
		t.Parallel()
		ctx, controller, _, asked := askingContext(t, permission.ReadOnly)
		a := approver{dir: dir}
		if ok, reason := a.decide(ctx, read(outside)); ok || reason != clihost.DenialMessage("read_only") {
			t.Fatalf("decide = %v %q, want the Read Only denial", ok, reason)
		}
		notAsked(t, controller, asked)
	})

	t.Run("full access reads outside the workspace", func(t *testing.T) {
		t.Parallel()
		ctx, controller, _, asked := askingContext(t, permission.FullAccess)
		if ok, reason := (&approver{dir: dir}).decide(ctx, read(outside)); !ok {
			t.Fatalf("Full Access refused a read: %s", reason)
		}
		notAsked(t, controller, asked)
	})

	t.Run("a dropped file needs no approval", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []permission.Mode{permission.ReadOnly, permission.Ask} {
			ctx, controller, _, asked := askingContext(t, mode)
			if ok, reason := (&approver{dir: dir}).decide(ctx, read(dropped)); !ok {
				t.Fatalf("%s refused a file from ~/drop: %s", mode, reason)
			}
			notAsked(t, controller, asked)
		}
	})

	t.Run("a path the CLI left empty or relative is privileged", func(t *testing.T) {
		t.Parallel()
		ctx, controller, _, asked := askingContext(t, permission.ReadOnly)
		a := approver{dir: dir}
		for _, path := range []string{"", "notes.txt"} {
			if ok, _ := a.decide(ctx, read(path)); ok {
				t.Fatalf("Read Only read %q", path)
			}
		}
		notAsked(t, controller, asked)
	})
}

// shellAsked is one shell request of the wire's shape (h5b-rules, 2026-12-07):
// the same call asks twice, once for the path of its executable and once for
// its commands, with the same command both times.
func shellAsked(id, call, command string) map[string]any {
	return step(eventPermissionRequested, map[string]any{"requestId": id, "permissionRequest": map[string]any{
		"kind": kindShell, "toolCallId": call, "fullCommandText": command, "intention": "xb",
		"commands": []map[string]any{{"identifier": strings.Fields(command)[0], "readOnly": false}}}})
}

// One call that asks twice for its shell puts the person one prompt (U8), and
// both answers are approve-once: the CLI is never told to remember one.
func TestOneCallsShellIsPutToThePersonOnce(t *testing.T) {
	t.Parallel()
	const command = "/usr/bin/rm -f victim5.txt"
	f := newFakeTurn(t, []map[string]any{
		step(eventToolStart, map[string]any{"toolCallId": "c1", "toolName": "bash", "arguments": map[string]any{"command": command}}),
		shellAsked("r1", "c1", command),
		await(methodPermissionAnswer),
		shellAsked("r2", "c1", command),
		await(methodPermissionAnswer),
		step(idle, idling),
	})
	ctx, controller, key, asked := askingContext(t, permission.Ask)
	done := make(chan error, 1)
	go func() {
		_, err := f.respondWith(t, ctx, llm.Request{Model: selected, Input: []llm.Item{user("rm")}}, identity())
		done <- err
	}()
	answerPending(t, controller, key, true)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	session := sessionUUID("", "session-1")
	answers := callsTo(f.files.calls(t), methodPermissionAnswer)
	want := []string{
		`{"sessionId":"` + session + `","requestId":"r1","result":{"kind":"approve-once"}}`,
		`{"sessionId":"` + session + `","requestId":"r2","result":{"kind":"approve-once"}}`,
	}
	if !slices.Equal(paramsOf(answers), want) {
		t.Fatalf("answers = %q, want %q", paramsOf(answers), want)
	}
	if n := asked(); n != 1 {
		t.Fatalf("Unreal asked %d times, want one", n)
	}
}

// The remembered approval is one call's: another command, or a first request
// the person refused, is put to the person as before.
func TestOnlyTheSameApprovedShellIsReused(t *testing.T) {
	t.Parallel()
	const command = "/usr/bin/rm -f victim5.txt"

	t.Run("another command asks again", func(t *testing.T) {
		t.Parallel()
		ctx, controller, key, asked := askingContext(t, permission.Ask)
		a := approver{dir: t.TempDir()}
		done := make(chan bool, 1)
		go func() {
			ok, _ := a.decide(ctx, shellRequest("r1", "c1", command))
			done <- ok
		}()
		answerPending(t, controller, key, true)
		if !<-done {
			t.Fatal("the first request was refused")
		}
		go func() {
			ok, _ := a.decide(ctx, shellRequest("r2", "c1", "/usr/bin/rm -f victim6.txt"))
			done <- ok
		}()
		if pending := answerPending(t, controller, key, true); pending.Tool != tool.BashName {
			t.Fatalf("pending = %+v", pending)
		}
		if !<-done {
			t.Fatal("the second request was refused")
		}
		if n := asked(); n != 2 {
			t.Fatalf("Unreal asked %d times, want two", n)
		}
	})

	t.Run("another call asks again", func(t *testing.T) {
		t.Parallel()
		ctx, controller, key, asked := askingContext(t, permission.Ask)
		a := approver{dir: t.TempDir()}
		done := make(chan bool, 1)
		for _, call := range []string{"c1", "c2"} {
			go func() {
				ok, _ := a.decide(ctx, shellRequest("r-"+call, call, command))
				done <- ok
			}()
			answerPending(t, controller, key, true)
			if !<-done {
				t.Fatalf("%s was refused", call)
			}
		}
		if n := asked(); n != 2 {
			t.Fatalf("Unreal asked %d times, want two", n)
		}
	})

	t.Run("a refused request asks again", func(t *testing.T) {
		t.Parallel()
		ctx, controller, key, asked := askingContext(t, permission.Ask)
		a := approver{dir: t.TempDir()}
		done := make(chan struct {
			ok     bool
			reason string
		}, 1)
		go func() {
			ok, reason := a.decide(ctx, shellRequest("r1", "c1", command))
			done <- struct {
				ok     bool
				reason string
			}{ok, reason}
		}()
		answerPending(t, controller, key, false)
		if got := <-done; got.ok {
			t.Fatal("the refused request was approved")
		}
		go func() {
			ok, reason := a.decide(ctx, shellRequest("r2", "c1", command))
			done <- struct {
				ok     bool
				reason string
			}{ok, reason}
		}()
		answerPending(t, controller, key, true)
		if got := <-done; !got.ok {
			t.Fatalf("the second request was refused: %s", got.reason)
		}
		if n := asked(); n != 2 {
			t.Fatalf("Unreal asked %d times, want two", n)
		}
	})

	t.Run("a request without a tool call id asks again", func(t *testing.T) {
		t.Parallel()
		ctx, controller, key, asked := askingContext(t, permission.Ask)
		a := approver{dir: t.TempDir()}
		done := make(chan bool, 1)
		for range 2 {
			go func() {
				ok, _ := a.decide(ctx, shellRequest("r", "", command))
				done <- ok
			}()
			answerPending(t, controller, key, true)
			if !<-done {
				t.Fatal("a request without a call id was refused")
			}
		}
		if n := asked(); n != 2 {
			t.Fatalf("Unreal asked %d times, want two", n)
		}
	})
}

// A hook never runs before the events the CLI sent before it. The service
// takes the hook first and drains after, so a tool.execution_start that
// arrives between a drain and a take is still handled before the hook's gate
// reads the tool; draining first would let the gate see no tool at all and
// miss the MCP server of a call.
//
// Holding the event queue makes the order visible: while the events cannot be
// read, the hook is taken only if the take comes first.
func TestHookIsTakenBeforeTheEventsAreRead(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	mcp := false
	tr := newTurn(t.Context(), llm.RequestOptions{}, selected, "session-1", nil, func(_ context.Context, _ toolHookInput, isMCP bool) preToolUseOutput {
		mu.Lock()
		defer mu.Unlock()
		mcp = isMCP
		return preToolUseOutput{PermissionDecision: "deny"}
	}, nil)
	defer tr.stop()
	tr.events.push(sessionEvent{Type: eventToolStart, Data: jsontext.Value(`{"toolCallId":"c1","toolName":"probe-probe_echo","mcpServerName":"probe"}`)})
	tr.hooks.push(&hookCall{
		params: hookParams{SessionID: "session-1", HookType: hookPreToolUse, Input: jsontext.Value(`{"toolCallId":"c1","toolName":"probe-probe_echo"}`)},
		answer: make(chan any, 1),
	})
	tr.events.mu.Lock()
	served := make(chan struct{})
	go func() {
		tr.serveHooks()
		close(served)
	}()
	// The hook is off the queue while the events are still unread.
	waitFor(t, 10*time.Second, func() string {
		tr.hooks.mu.Lock()
		defer tr.hooks.mu.Unlock()
		if len(tr.hooks.queued) != 0 {
			return ""
		}
		return "taken"
	})
	tr.events.mu.Unlock()
	<-served
	mu.Lock()
	defer mu.Unlock()
	if !mcp {
		t.Fatal("the gate ran before the tool's tool.execution_start was read")
	}
}

// A one-stage read or search inside the workspace is denied at the preToolUse
// gate with the CLI's own read, search and list tools named (2-1): view, grep
// and glob are the names its session's tools list showed. The Host's own
// commands and every other command decide nothing, as they did.
func TestGateAnswersWorkspaceReadsWithoutRunningThem(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, name := range []string{"a.go", "go.mod"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("text\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a := approver{dir: dir}
	ctx, _, _ := modeContext(t, permission.FullAccess)
	read := func(command string) toolHookInput {
		raw, err := json.Marshal(map[string]string{"command": command})
		if err != nil {
			t.Fatal(err)
		}
		return toolHookInput{ToolCallID: "c1", ToolName: toolBash, ToolArgs: raw, Cwd: dir}
	}
	for _, command := range []string{"cat a.go", "grep -rn text", "sed -n '1,20p' a.go", "cd " + dir + " && cat go.mod", "rg -n text", "find . -name '*.go'"} {
		answer := a.gate(ctx, read(command), false)
		if answer.PermissionDecision != "deny" || answer.PermissionDecisionReason != permission.WorkspaceReadMessage("Use view, grep or glob instead, and put several independent view calls in one response.") || answer.ModifiedArgs != nil {
			t.Fatalf("%q: gate = %+v", command, answer)
		}
	}
	const cli = "/opt/unreal/bin/unreal"
	host := approver{dir: dir, cli: cli, contextCLI: cli}
	for _, command := range []string{"git log --oneline -5", "go test ./harness/", "cat /etc/hostname", "grep -c text a.go", "ls", "head -n 5 go.mod | cat"} {
		if answer := a.gate(ctx, read(command), false); answer.PermissionDecision != "" || answer.PermissionDecisionReason != "" || answer.ModifiedArgs != nil {
			t.Fatalf("%q: gate = %+v, want no decision", command, answer)
		}
	}
	for _, command := range []string{cli + " subagent wait H", cli + " state show"} {
		if answer := host.gate(ctx, read(command), false); answer.PermissionDecision != "" || answer.PermissionDecisionReason != "" || answer.ModifiedArgs != nil {
			t.Fatalf("Host command %q: gate = %+v, want no decision", command, answer)
		}
	}
}

// A fresh CLI process can reuse a toolCallId from the previous turn. The
// second call still needs its own decision, even for the same command.
func TestShellApprovalEndsWithTheCopilotTurn(t *testing.T) {
	t.Parallel()
	const cmd = "printf test > example.txt"
	steps := func(id string) []map[string]any {
		return []map[string]any{shellAsked(id, "call-1", cmd), await(methodPermissionAnswer), step(idle, idling)}
	}
	f := newFakeTurn(t, steps("before"))
	ctx, controller, key := modeContext(t, permission.FullAccess)
	ask := func(id, want string) {
		t.Helper()
		if _, err := f.respondWith(t, ctx, llm.Request{Model: selected, Input: []llm.Item{user(id)}}, identity()); err != nil {
			t.Fatal(err)
		}
		if got := permitReply(t, f.files.calls(t), id); got.Kind != want {
			t.Fatalf("%s answer = %+v, want %s", id, got, want)
		}
	}
	ask("before", permissionApproveOnce)
	if err := controller.SetMode(key, controller.Snapshot().Revision, permission.ReadOnly); err != nil {
		t.Fatal(err)
	}
	f.setSteps(t, steps("after"))
	ask("after", permissionReject)
}
