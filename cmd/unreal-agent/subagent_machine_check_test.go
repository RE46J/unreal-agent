//go:build linux || darwin

package main

import (
	"bytes"
	"encoding/json/v2"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

func TestSubagentCLIMachineCheckFlags(t *testing.T) {
	check := make(chan subagent.BriefFields, 1)
	socket := filepath.Join(privateCLIDirectory(t), "host.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/version":
			w.Write([]byte(`{"Version":{"Generation":"generation"}}` + "\n"))
		case "/v1/extension":
			var q modelRequest
			if err := json.UnmarshalRead(r.Body, &q); err != nil {
				t.Error(err)
				return
			}
			check <- q.Brief
			// The start itself is not what this test checks.
			w.Write([]byte(`{"Error":"stop_after_capture"}` + "\n"))
		default:
			t.Error("unexpected gateway request", r.URL.Path)
			http.Error(w, "unexpected", 500)
		}
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	t.Setenv(subagentSocketEnv, socket)
	t.Setenv(subagentSessionEnv, "parent")

	var out bytes.Buffer
	args := []string{"start", "--task", "work", "--check-command", "go test ./...", "--check-paths", "a.go, b/**"}
	if err := runSubagentCLI(t.Context(), args, strings.NewReader(""), &out); err == nil {
		t.Fatal("start unexpectedly succeeded")
	}
	brief := <-check
	want := subagent.MachineCheck{Command: "go test ./...", Paths: "a.go, b/**"}
	if brief.MachineCheck != want {
		t.Fatalf("machine check = %+v", brief.MachineCheck)
	}

	for _, args := range [][]string{
		{"start", "--task", "work", "--check-command", "go test ./..."},
		{"start", "--task", "work", "--check-paths", "a.go"},
	} {
		out.Reset()
		err := runSubagentCLI(t.Context(), args, strings.NewReader(""), &out)
		if err == nil || !strings.Contains(err.Error(), "use --check-command and --check-paths together") {
			t.Fatalf("one flag alone = %v", err)
		}
	}
	select {
	case brief := <-check:
		t.Fatalf("half a machine check reached the host: %+v", brief)
	default:
	}
}
