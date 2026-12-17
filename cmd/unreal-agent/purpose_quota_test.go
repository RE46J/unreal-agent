package main

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/responsesapi"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestPurposeQuotaRequiresConfirmedRejection(t *testing.T) {
	d := &responsesapi.FailureDiagnostic{Stage: "http_status", Status: 429, Reason: "usage_limit_reached"}
	err := &provider.Error{Diagnostic: d}
	if !rejectedForQuota(llm.Response{}, err) {
		t.Fatal("missed quota")
	}
	if rejectedForQuota(llm.Response{Output: []llm.Item{{}}}, err) {
		t.Fatal("partial response")
	}
	d.Stage = "stream_error"
	if rejectedForQuota(llm.Response{}, err) {
		t.Fatal("stream")
	}
	d.Stage, d.Reason = "http_status", "rate_limited"
	if rejectedForQuota(llm.Response{}, err) {
		t.Fatal("throttling")
	}
}

func TestPurposeQuotaIsScopedToExactChoiceAndNeverWraps(t *testing.T) {
	cfg := initialPurposes()
	cfg.Purposes[0].Candidates = []subagentModelChoice{{Provider: "p", Model: "one"}, {Provider: "p", Model: "manual"}, {Provider: "x", Model: "next", AllowFallback: true}, {Provider: "y", Model: "last", AllowFallback: true}}
	a := sessionstore.RuntimeSelection{Provider: "p", Model: "one"}
	if result := mainAlternatives(cfg, a); len(result) != 2 || result[0].Provider != "x" || result[1].Provider != "y" {
		t.Fatal(result)
	}
	a.Fast = true
	if len(mainAlternatives(cfg, a)) > 0 {
		t.Fatal("different Fast")
	}
	a.Fast = false
	a.Model = "manual"
	if len(mainAlternatives(cfg, a)) > 0 {
		t.Fatal("manual override")
	}
	a.Provider, a.Model = "y", "last"
	if len(mainAlternatives(cfg, a)) > 0 {
		t.Fatal("loop")
	}
}

func TestPurposeQuotaResumesMainOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "roles.json")
	cfg := initialPurposes()
	cfg.Purposes[0].Candidates = []subagentModelChoice{{Provider: "openai-codex", Model: "gpt-6.1-sol", Effort: "low"}, {Provider: "openai-codex", Model: "manual", Effort: "low"}, {Provider: "openai-codex", Model: "model-b", Effort: "high", AllowFallback: true}}
	if err := writePurposeConfig(path+".purposes", cfg); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req multiWire
		if err := json.UnmarshalRead(r.Body, &req); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if calls.Add(1) == 1 {
			if req.Model != "gpt-6.1-sol" {
				t.Error(req.Model)
			}
			w.WriteHeader(429)
			fmt.Fprintf(w, `{"error":{"type":"usage_limit_reached","resets_at":%d}}`, time.Now().Add(time.Hour).Unix())
			return
		}
		if req.Model != "model-b" {
			t.Error(req.Model)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"new","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"resumed quota fixture"}]}]}}`+"\n\n")
	}))
	t.Cleanup(server.Close)
	client, _, _ := startInteractiveHost(t, codexServeConfiguration(dir, server.URL), "--normal-runtime", "--codex-auth-file", writeSwitchCodexAuth(t), "--subagent-model-file", path)
	const id = "automatic-quota"
	view, err := client.Open(t.Context(), host.Create, id)
	if err != nil {
		t.Fatal(err)
	}
	submitInteractive(t, client, view, "work", "Finish after a quota rejection.")
	end := inspectInteractive(t, client, id, func(v host.View) bool { return hasFinalText(v, "resumed quota fixture") && v.Progress == nil })
	stopMultiSession(t, client, view)
	if calls.Load() != 2 || !runtimeChoiceRecorded(end, sessionstore.HostRuntimeApplied, "model-b") {
		t.Fatalf("calls %d", calls.Load())
	}
}

func TestPurposeMainGrantRevokedBeforeSelection(t *testing.T) {
	s := subagentModelScope{defaultFile: filepath.Join(t.TempDir(), "roles.json"), sessionDirectory: t.TempDir()}
	const id = "example"
	cfg, err := s.purposes(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Purposes[0].Candidates = []subagentModelChoice{{Provider: "p", Model: "one"}, {Provider: "q", Model: "two", AllowFallback: true}}
	cfg, err = s.savePurposes(id, cfg)
	if err != nil {
		t.Fatal(err)
	}
	sel := sessionstore.RuntimeSelection{Provider: "q", Model: "two"}
	calls := 0
	apply := func() error { calls++; return nil }
	if err := s.withMainGrant(id, cfg.Revision, sel, apply); err != nil || calls != 1 {
		t.Fatal(err, calls)
	}
	sel.Fast = true
	if err := s.withMainGrant(id, cfg.Revision, sel, apply); err != host.ErrConflict {
		t.Fatal("wrong mode", err)
	}
	sel.Fast = false
	cfg.Purposes[0].Candidates[1].AllowFallback = false
	revoked, err := s.savePurposes(id, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, rev := range []uint64{cfg.Revision, revoked.Revision} {
		if err := s.withMainGrant(id, rev, sel, apply); err != host.ErrConflict || calls != 1 {
			t.Fatal("revoked", err, calls)
		}
	}
}

func TestPurposeSavedGrantThroughLocalGateway(t *testing.T) {
	ctx := t.Context()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected inference"); w.WriteHeader(400) }))
	defer endpoint.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "roles.json")
	cfg := initialPurposes()
	cfg.Purposes[0].Candidates = []subagentModelChoice{{Provider: "openai-codex", Model: "missing"}, {Provider: "openai-codex", Model: "model-b", Effort: "high", AllowFallback: true}}
	if err := writePurposeConfig(path+".purposes", cfg); err != nil {
		t.Fatal(err)
	}
	client, _, _ := startInteractiveHost(t, codexServeConfiguration(dir, endpoint.URL), "--normal-runtime", "--codex-auth-file", writeSwitchCodexAuth(t), "--subagent-model-file", path)
	for _, revoked := range []bool{true, false} {
		id := session.ID("grant-open")
		if revoked {
			id = "grant-revoked"
		}
		v, err := client.Open(ctx, host.Create, id)
		if err != nil {
			t.Fatal(err)
		}
		p := modelRequest{Action: "model.purposes", ID: id, Generation: v.Generation}
		out, err := modelExchange(ctx, client.Extension, p)
		if err != nil || out.PurposeSettings == nil {
			t.Fatal(err)
		}
		rev := out.PurposeSettings.Revision
		if revoked {
			p.PurposeSettings = out.PurposeSettings
			p.PurposeSettings.Purposes[0].Candidates[1].AllowFallback = false
			if _, err = modelExchange(ctx, client.Extension, p); err != nil {
				t.Fatal(err)
			}
		}
		q := modelRequest{Action: "model.select", ID: id, Generation: v.Generation, Selection: sessionstore.RuntimeSelection{Version: 1, Provider: "openai-codex", Model: "model-b", Effort: "high", RequestID: "fallback-test"}, FallbackRevision: &rev}
		reply, err := modelExchange(ctx, client.Extension, q)
		if (err != nil) != revoked || reply.MayTryCandidate {
			t.Fatal(id, rev, reply.Error, err)
		}
		stopMultiSession(t, client, v)
	}
}
