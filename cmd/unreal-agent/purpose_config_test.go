//go:build linux || darwin

package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

func TestPurposeScopesAndLegacyRoleUpdate(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	scope := subagentModelScope{defaultFile: filepath.Join(dir, "roles.json"), sessionDirectory: dir}
	if _, err := scope.read(ctx, "legacy"); err != nil {
		t.Fatal(err)
	}
	if err := scope.seedPurposes("before"); err != nil {
		t.Fatal(err)
	}
	cfg, err := scope.purposes(ctx, "")
	if err != nil || len(cfg.Purposes) != 8 {
		t.Fatal(cfg, err)
	}
	cfg.Purposes = append(cfg.Purposes, purposeDefinition{ID: "perf", Role: "worker", Name: "性能調査", Candidates: []subagentModelChoice{{Provider: "p", Model: "m"}}})
	cfg, err = scope.savePurposes("", cfg)
	if err != nil || cfg.Revision != 1 {
		t.Fatal(cfg, err)
	}
	for _, id := range []string{"legacy", "before"} {
		c, err := scope.purposes(ctx, session.ID(id))
		if err != nil || len(c.Purposes) != 8 || c.Revision != 0 {
			t.Fatal(id, c, err)
		}
	}
	if err := scope.seedPurposes("new"); err != nil {
		t.Fatal(err)
	}
	if _, err := scope.read(ctx, "new"); err != nil {
		t.Fatal(err)
	}
	newer, err := scope.purposes(ctx, "new")
	if err != nil || len(newer.Purposes) != 9 || newer.Revision != 1 {
		t.Fatal(newer, err)
	}
	newer.Purposes[8].Name = "性能測定"
	if _, err := scope.savePurposes("new", newer); err != nil {
		t.Fatal(err)
	}
	if _, err := scope.savePurposes("new", newer); !errors.Is(err, errPurposeEdit) {
		t.Fatal("stale editor", err)
	}
	if _, err := scope.update("new", true, func(role *subagentModel) bool {
		*role = subagentModel{Version: 1, Provider: "openai-codex"}
		return true
	}); err != nil {
		t.Fatal("legacy --all-sessions must not read our snapshots", err)
	}
	child := scope
	child.parent = "new"
	follow, err := child.purposes(ctx, "lead")
	if err != nil || follow.Purposes[8].Name != "性能測定" || follow.Purposes[8].ID != "perf" || follow.Revision != 2 {
		t.Fatal("grandchild inheritance", follow, err)
	}
	def, err := scope.purposes(ctx, "")
	if err != nil || def.Purposes[8].Name != "性能調査" || def.Revision != 1 {
		t.Fatal("leaked changes", def, err)
	}
	if st, err := os.Stat(scope.purposeFile("new")); err != nil || st.Mode().Perm() != 0600 {
		t.Fatal(st, err)
	}
	broken := []byte(`{"Version":42}`)
	if err := os.WriteFile(scope.purposeFile("new"), broken, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := scope.purposes(ctx, "new"); err == nil {
		t.Fatal("treated unreadable scope as missing")
	}
	if _, err := scope.savePurposes("new", newer); err == nil {
		t.Fatal("overwrote unreadable scope")
	}
}

func TestPurposeSettingsValidate(t *testing.T) {
	good := initialPurposes()
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for i, mutate := range []func(*purposeConfig){
		func(c *purposeConfig) { c.Purposes[0].Disabled = true },
		func(c *purposeConfig) { c.Purposes[3].Role = "main" },
		func(c *purposeConfig) { c.Purposes[2].Name = c.Purposes[1].Name },
		func(c *purposeConfig) { c.Purposes[2].ID = c.Purposes[1].ID },
		func(c *purposeConfig) { c.Purposes[2].Description = "\nUnexpected" },
		func(c *purposeConfig) {
			c.Purposes[2].Candidates = []subagentModelChoice{{Provider: "p", Model: "m"}, {Provider: "p", Model: "m", Effort: "high"}}
		},
		func(c *purposeConfig) {
			c.Purposes[2].Candidates = []subagentModelChoice{{Provider: "p", Model: "m", Fast: true}}
		},
	} {
		cp := good.Clone()
		mutate(&cp)
		if cp.Validate() == nil {
			t.Errorf("bad config %d accepted", i)
		}
	}
}

func TestPurposeSettingsGatewayIsolationAndNoImplicitApply(t *testing.T) {
	ctx := t.Context()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected model request %s", r.URL.Path)
		w.WriteHeader(400)
	}))
	defer endpoint.Close()
	dir := privateCLIDirectory(t)
	auth := filepath.Join(dir, "auth.json")
	writeCodexAuth(t, auth, "model-token-sensitive", "model-account-sensitive")
	cache := []byte(`{"models":[{"slug":"model-b","display_name":"Model B","visibility":"list","supported_reasoning_levels":[{"effort":"high"}],"default_reasoning_level":"high","context_window":272000,"service_tiers":[{"id":"priority","name":"Fast"}]}]}`)
	if err := os.WriteFile(filepath.Join(dir, "models_cache.json"), cache, 0600); err != nil {
		t.Fatal(err)
	}
	client, _, _ := startInteractiveHost(t, codexServeConfiguration(dir, endpoint.URL), "--codex-auth-file", auth, "--subagent-model-file", filepath.Join(dir, "roles.json"))
	v, err := client.Open(ctx, host.Create, "purpose-test")
	if err != nil {
		t.Fatal(err)
	}
	q := modelRequest{Action: "model.purposes", ID: "purpose-test", Generation: v.Generation}
	out, err := modelExchange(ctx, client.Extension, q)
	if err != nil || out.PurposeSettings == nil {
		t.Fatal(out, err)
	}
	if active := out.SubagentRoles["main"]; active.Binding != "" || active.RequestID != "" {
		t.Fatal("unexpected runtime metadata in purpose editor")
	}
	cfg := out.PurposeSettings
	cfg.Purposes[0].Candidates = []subagentModelChoice{{Provider: "openai-codex", Model: "model-b", Effort: "high", Fast: true}}
	q.PurposeSettings = cfg
	saved, err := modelExchange(ctx, client.Extension, q)
	if err != nil || saved.PurposeSettings == nil || saved.PurposeSettings.Revision != 1 {
		t.Fatal(saved, err)
	}
	if saved.SubagentRoles["main"].Model == "model-b" {
		t.Fatal("changed active selection during save")
	}
	if _, err := modelExchange(ctx, client.Extension, q); err == nil || !strings.Contains(err.Error(), "変更") {
		t.Fatal("stale edit", err)
	}
	bad := saved.PurposeSettings.Clone()
	bad.Purposes[0].Candidates[0].Effort = "low"
	q.PurposeSettings = &bad
	if _, err := modelExchange(ctx, client.Extension, q); err == nil {
		t.Fatal("unsupported effort persisted")
	}
	q.PurposeSettings = nil
	again, err := modelExchange(ctx, client.Extension, q)
	if err != nil || again.PurposeSettings.Revision != 1 || !slices.Equal(again.PurposeSettings.Purposes[0].Candidates, cfg.Purposes[0].Candidates) {
		t.Fatal(again, err)
	}
	q.PurposeDefaults = true
	defaults, err := modelExchange(ctx, client.Extension, q)
	if err != nil || defaults.PurposeSettings.Revision != 0 || len(defaults.PurposeSettings.Purposes[0].Candidates) > 0 {
		t.Fatal(defaults, err)
	}
	q.Generation = "stale"
	if _, err := modelExchange(ctx, client.Extension, q); err == nil {
		t.Fatal("accepted stale session")
	}
}
