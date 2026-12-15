//go:build linux || darwin

package main

import (
	"bytes"
	"encoding/json/v2"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/subagent/machinecheck"
)

func TestSubagentListAndShowFlags(t *testing.T) {
	var ops []operation.Operation
	for _, status := range []operation.Status{operation.StatusReady, operation.StatusAwaiting, operation.StatusCompleted, operation.StatusFailed, operation.StatusCanceled} {
		spec, err := subagent.NewSpec(subagent.Plan{Version: 1, Action: "start", ParentID: "parent", Template: "worker", Text: "original task", Configuration: &subagent.Template{Workspace: t.TempDir(), Runtime: []byte(`{}`)}})
		if err != nil {
			t.Fatal(err)
		}
		ops = append(ops, operation.Operation{ID: operation.ID("handle-" + string(status)), ToolName: "SubagentStart", Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength, Status: status})
	}
	socket := filepath.Join(t.TempDir(), "host.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var current atomic.Pointer[[]operation.Operation]
	current.Store(&ops)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/extension":
			var req struct{ Action string }
			if err := json.UnmarshalRead(r.Body, &req); err != nil {
				t.Error(err)
				return
			}
			if req.Action != "child.list" {
				w.Write([]byte(`{"Error":"unsupported_action"}`)) // optional usage
				return
			}
			var children []childState
			for _, op := range *current.Load() {
				child, _ := decodeChildState("parent", op)
				children = append(children, child)
			}
			data, _ := json.Marshal(modelReply{Children: children})
			w.Write(data)
		case "/v1/operation":
			var req struct{ OperationID operation.ID }
			if err := json.UnmarshalRead(r.Body, &req); err != nil || req.OperationID != "handle-completed" {
				t.Errorf("unexpected Operation request: %+v (%v)", req, err)
				return
			}
			for _, op := range *current.Load() {
				if op.ID == req.OperationID {
					data, _ := json.Marshal(struct{ Operation operation.Operation }{op})
					w.Write(append(data, '\n'))
					return
				}
			}
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.Error(w, "unexpected request", 500)
		}
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	t.Setenv(subagentSocketEnv, socket)
	t.Setenv(subagentSessionEnv, "parent")
	for _, tc := range []struct {
		name string
		args []string
		want []string
		omit []string
	}{
		{"active", []string{"list"}, []string{"handle-ready", "handle-awaiting", "ended: 1 completed, 1 failed, 1 canceled (subagent list --all)"}, []string{"handle-completed", "handle-failed", "handle-canceled"}},
		{"all", []string{"list", "--all"}, []string{"handle-ready", "handle-awaiting", "handle-completed", "handle-failed", "handle-canceled"}, []string{"ended:"}},
		{"report", []string{"show", "handle-completed"}, []string{"handle-completed"}, []string{"task:", "original task"}},
		{"task-after", []string{"show", "handle-completed", "--task"}, []string{"task: original task"}, nil},
		{"task-before", []string{"show", "--task", "handle-completed"}, []string{"task: original task"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := runSubagentCLI(t.Context(), tc.args, strings.NewReader(""), &out); err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("missing %q in %q", want, out.String())
				}
			}
			for _, omit := range tc.omit {
				if strings.Contains(out.String(), omit) {
					t.Errorf("unexpected %q in %q", omit, out.String())
				}
			}
		})
	}
	ended := ops[2:]
	current.Store(&ended)
	var out bytes.Buffer
	if err := runSubagentCLI(t.Context(), []string{"list"}, nil, &out); err != nil || out.String() != "ended: 1 completed, 1 failed, 1 canceled (subagent list --all)\n" {
		t.Fatalf("ended-only list = %q, %v", out.String(), err)
	}
	current.Store(new([]operation.Operation))
	for _, args := range [][]string{{"list"}, {"list", "--all"}} {
		out.Reset()
		if err := runSubagentCLI(t.Context(), args, nil, &out); err != nil || out.String() != "No children in this Session.\n" {
			t.Fatalf("empty list = %q, %v", out.String(), err)
		}
	}
}

func TestSubagentReportRetainsResultsAndApprovals(t *testing.T) {
	child := childState{Handle: "handle", Task: "original task", Approvals: []subagent.Approval{{ID: "request", Tool: "Bash", Scope: "command"}}, Finish: &sessionstore.FinishRecord{Result: sessionstore.FinishResult{Status: "completed", Summary: "result details", ChangedFiles: []string{"file.go"}, Tests: []string{"focused: PASS"}, Blockers: []string{"parent decision"}}}}
	var out bytes.Buffer
	child.report(&out, "unreal-agent", false)
	for _, want := range []string{"approval needed: request request: Bash command", "result: completed", "summary: result details", "changed files:\n  - file.go", "tests:\n  - focused: PASS", "blockers:\n  - parent decision"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in %q", want, out.String())
		}
	}
	if strings.Contains(out.String(), "original task") {
		t.Fatal("report repeated the task")
	}
}

// The report shows what the harness found: the state, the command and how it
// ended, the commits and changed files, the reasons, and the end of the output.
func TestSubagentReportShowsTheMachineCheck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check machinecheck.Result
		want  []string
		omit  []string
	}{
		{name: "passed", check: machinecheck.Result{Passed: true, Command: "go test ./...", Exit: 0, Duration: 2500 * time.Millisecond,
			Commits: []string{"abc1234"}, Changed: []string{"harness/a.go"}, OutputTail: "ok\n"},
			want: []string{"machine check: passed", "  command: go test ./...", "  exit: 0", "  time: 2.5s", "    - abc1234", "    - harness/a.go", "  reasons: none", "    ok"},
			omit: []string{"  reason:"}},
		{name: "failed", check: machinecheck.Result{Command: "make check", Exit: 2, Duration: 1500 * time.Millisecond,
			Reasons: []string{"command exited with status 2", "outside the allowed paths: b.go"}, Changed: []string{"b.go"}, OutputTail: "boom\n"},
			want: []string{"machine check: failed", "  exit: 2", "    - command exited with status 2", "    - outside the allowed paths: b.go", "    boom"},
			omit: []string{"machine check: passed"}},
		{name: "not run", check: machinecheck.Result{Command: "make check", NotRun: "permission mode Read Only does not run commands without approval"},
			want: []string{"machine check: not run", "  reason: permission mode Read Only does not run commands without approval", "  command: make check"},
			omit: []string{"  exit:", "  time:"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := childState{Handle: "handle", Check: &tc.check}
			var out bytes.Buffer
			child.report(&out, "unreal-agent", false)
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("missing %q in %q", want, out.String())
				}
			}
			for _, omit := range tc.omit {
				if strings.Contains(out.String(), omit) {
					t.Errorf("unexpected %q in %q", omit, out.String())
				}
			}
		})
	}
	// A child without a check reads exactly as before.
	child := childState{Handle: "handle"}
	var out bytes.Buffer
	child.report(&out, "unreal-agent", false)
	if strings.Contains(out.String(), "machine check") {
		t.Fatalf("unchecked child = %q", out.String())
	}
}

// The check the manager kept on the child's handle reaches the report through
// the same decoding the list and show commands use.
func TestSubagentDecodesTheMachineCheckFromTheHandle(t *testing.T) {
	spec, err := subagent.NewSpec(subagent.Plan{Version: 1, Action: "start", ParentID: "parent", Template: "worker", Text: "task", Configuration: &subagent.Template{Workspace: t.TempDir(), Runtime: []byte(`{}`)}})
	if err != nil {
		t.Fatal(err)
	}
	op := operation.Operation{ID: "handle", ToolName: "SubagentStart", Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength, Status: operation.StatusCompleted}
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		t.Fatal(err)
	}
	check := machinecheck.Result{Passed: true, Command: "go test ./...", Changed: []string{"harness/a.go"}, OutputTail: "ok"}
	data, err := json.Marshal(subagent.Handle{Version: 1, ParentID: "parent", ChildID: subagent.ChildID("parent", op.ID), OperationID: op.ID, Check: &check})
	if err != nil {
		t.Fatal(err)
	}
	state.Handle = data
	step, err := operation.UpdateRemoteJob(op, state, operation.StatusCompleted)
	if err != nil {
		t.Fatal(err)
	}
	child, ok := decodeChildState("parent", *step.Operation)
	if !ok || child.Check == nil || !child.Check.Passed {
		t.Fatalf("child = %+v", child)
	}
	var out bytes.Buffer
	child.report(&out, "unreal-agent", false)
	if !strings.Contains(out.String(), "machine check: passed") || !strings.Contains(out.String(), "  command: go test ./...") {
		t.Fatalf("report = %q", out.String())
	}
}

func TestFirstLinePreservesUTF8(t *testing.T) {
	for _, text := range []string{strings.Repeat("a", 161), strings.Repeat("日", 60), strings.Repeat("a", 155) + "😀続き", strings.Repeat("a", 156) + "日続き"} {
		got := firstLine(text + "\nsecond line")
		if !utf8.ValidString(got) || len(got) > 160 || !strings.HasSuffix(got, "...") || !strings.HasPrefix(text, strings.TrimSuffix(got, "...")) {
			t.Errorf("invalid truncation: %q", got)
		}
	}
	if got := firstLine("  短い行\nsecond line"); got != "短い行" {
		t.Errorf("first line = %q", got)
	}
}
