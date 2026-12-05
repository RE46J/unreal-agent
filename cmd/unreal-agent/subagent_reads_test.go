//go:build linux || darwin

package main

import (
	"bytes"
	"encoding/json/v2"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

func TestSubagentSendParentPollsOnlyItsOperation(t *testing.T) {
	socket := filepath.Join(privateCLIDirectory(t), "host.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var pending atomic.Pointer[operation.Operation]
	var reads atomic.Int32
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/version":
			w.Write([]byte(`{"Version":{"Generation":"generation"}}` + "\n"))
		case "/v1/extension":
			var q modelRequest
			if err := json.UnmarshalRead(r.Body, &q); err != nil || q.Action != "child.send-parent" || q.Generation != "generation" || q.ID != "child" || q.InputID == "" || q.Task != "question" {
				t.Errorf("unexpected send-parent command: %+v (%v)", q, err)
				return
			}
			spec, err := subagent.NewSpec(subagent.Plan{Version: 1, Action: "parent", ParentID: q.ID, Text: q.Task})
			if err != nil {
				t.Error(err)
				return
			}
			op := operation.Operation{ID: operation.ID(q.InputID), ToolName: "SendParent", Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength}
			state, err := operation.DecodeRemoteJobState(op)
			if err != nil {
				t.Error(err)
				return
			}
			state.Handle, _ = json.Marshal(subagent.ParentMessageReceipt{Answer: "answer"})
			step, err := operation.UpdateRemoteJob(op, state, operation.StatusCompleted)
			if err != nil {
				t.Error(err)
				return
			}
			pending.Store(step.Operation)
			w.Write([]byte(`{}`))
		case "/v1/operation":
			var q struct{ OperationID operation.ID }
			op := pending.Load()
			if err := json.UnmarshalRead(r.Body, &q); err != nil || op == nil || q.OperationID != op.ID {
				t.Errorf("unexpected poll: %+v (%v)", q, err)
				return
			}
			if reads.Add(1) == 1 {
				w.Write([]byte(`{"Error":"not_found"}` + "\n"))
				return
			}
			data, _ := json.Marshal(struct{ Operation *operation.Operation }{op})
			w.Write(append(data, '\n'))
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.Error(w, "unexpected request", 500)
		}
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	client := gateway.NewClient(socket)
	defer client.Close()
	var output bytes.Buffer
	cli := subagentCLI{client: client, parent: "child", out: &output}
	if err := cli.sendParent(t.Context(), "question", false); err != nil || reads.Load() != 2 || output.String() != "answer\n" {
		t.Fatalf("got %q after %d Operation polls: %v", output.String(), reads.Load(), err)
	}
}
