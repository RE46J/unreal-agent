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

	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

func TestUsageCLIRequestsFullLedgerForTextAndJSON(t *testing.T) {
	socket := filepath.Join(privateCLIDirectory(t), "usage.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Action, Since string
			ParentID      session.ID
		}
		if err := json.UnmarshalRead(r.Body, &req); err != nil || r.URL.Path != "/v1/extension" || req.Action != "usage" || req.ParentID != "parent" || req.Since != "20m0s" {
			t.Errorf("wrong explicit usage request: %s %+v (%v)", r.URL.Path, req, err)
			http.Error(w, "wrong request", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"Usage":{"Root":"parent","Since":"20m0s","All":{"Totals":{"Calls":3}},"Recent":{"Totals":{"Calls":2}},"Sessions":[{"ID":"parent"},{"ID":"child"}]}}`))
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	t.Setenv(subagentSocketEnv, socket)
	t.Setenv(subagentSessionEnv, "parent")
	var out bytes.Buffer
	ctx := t.Context()
	if err := runUsageCLI(ctx, []string{"--since", "20m"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Session tree parent", "Tree all time · 3 calls", "Selected 20m0s · 2 calls", "Provider / model", "Role"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("explicit text omitted %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := runUsageCLI(ctx, []string{"--since", "20m", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var report subagent.UsageReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.Root != "parent" || report.All.Totals.Calls != 3 || report.Recent.Totals.Calls != 2 || len(report.Sessions) != 2 || report.Sessions[1].ID != "child" {
		t.Fatalf("explicit JSON lost the ledger: %s (%v)", out.String(), err)
	}
}
