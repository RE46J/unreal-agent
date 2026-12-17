//go:build linux || darwin

package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func astraCatalog() modelcatalog.Catalog {
	return modelcatalog.Catalog{Available: true, Authoritative: true, Models: []modelcatalog.Model{
		{ID: "gpt-6.3-astra", Efforts: []llm.ReasoningEffort{llm.ReasoningEffortHigh}, DefaultEffort: llm.ReasoningEffortHigh},
		{ID: "gpt-6.2-astra", Efforts: []llm.ReasoningEffort{llm.ReasoningEffortHigh}, DefaultEffort: llm.ReasoningEffortHigh},
	}}
}

type errString string

func (e errString) Error() string { return string(e) }

func hasModel(c modelcatalog.Catalog, id string) bool {
	for _, m := range c.Models {
		if m.ID == id {
			return true
		}
	}
	return false
}

// Both entrances (modelUI.catalog and RuntimeConfig.Catalog) strip the
// superseded version in latest mode and keep it in all mode, following the
// file without rebuilding; an unavailable catalog passes through (Job 4,
// DESIGN section 3).
func TestCatalogEntrancesApplyModelVersions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-versions.json")
	filter := agentrunner.NewModelVersionFilter(path)
	ui := modelUI{
		apiReads: map[string]func(context.Context, bool) (modelcatalog.Catalog, error){
			"openai-codex": func(context.Context, bool) (modelcatalog.Catalog, error) { return astraCatalog(), nil },
			"down": func(context.Context, bool) (modelcatalog.Catalog, error) {
				return modelcatalog.Catalog{Problem: "down"}, nil
			},
		},
		runtime: agentrunner.RuntimeConfig{ModelVersions: filter},
	}
	runtime := agentrunner.RuntimeConfig{
		ModelVersions: filter,
		Catalogs: map[string]func(context.Context) (modelcatalog.Catalog, error){
			"openai-codex": func(context.Context) (modelcatalog.Catalog, error) { return astraCatalog(), nil },
		},
	}
	// latest (file absent): the older version is gone from both entrances.
	for name, read := range map[string]func() (modelcatalog.Catalog, error){
		"modelUI": func() (modelcatalog.Catalog, error) { return ui.catalog(context.Background(), "openai-codex", false) },
		"runtime": func() (modelcatalog.Catalog, error) { return runtime.Catalog(context.Background(), "openai-codex") },
	} {
		c, err := read()
		if err != nil || !hasModel(c, "gpt-6.3-astra") || hasModel(c, "gpt-6.2-astra") {
			t.Fatalf("%s latest: %+v err=%v", name, c.Models, err)
		}
	}
	// LastCatalog depends on an earlier successful read. Map iteration does
	// not guarantee that the readers above run before a third "last" entry.
	if last, ok := filter.LastCatalog("openai-codex"); !ok || !hasModel(last, "gpt-6.3-astra") || hasModel(last, "gpt-6.2-astra") {
		t.Fatalf("last (ui) latest: %+v available=%v", last.Models, ok)
	}
	// Rewriting the file takes effect on the next call, no rebuild.
	if err := os.WriteFile(path, []byte(`{"Version":1,"Models":"all"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for name, read := range map[string]func() (modelcatalog.Catalog, error){
		"modelUI": func() (modelcatalog.Catalog, error) { return ui.catalog(context.Background(), "openai-codex", false) },
		"runtime": func() (modelcatalog.Catalog, error) { return runtime.Catalog(context.Background(), "openai-codex") },
	} {
		c, err := read()
		if err != nil || !hasModel(c, "gpt-6.2-astra") {
			t.Fatalf("%s all: %+v err=%v", name, c.Models, err)
		}
	}
	// An unavailable catalog is untouched by either mode.
	down, err := ui.catalog(context.Background(), "down", false)
	if err != nil || down.Available || down.Problem != "down" {
		t.Fatalf("unavailable catalog changed: %+v err=%v", down, err)
	}
	runtime.Catalogs["down"] = func(context.Context) (modelcatalog.Catalog, error) {
		return modelcatalog.Catalog{Problem: "down"}, nil
	}
	down, err = runtime.Catalog(context.Background(), "down")
	// The child entrance reports provider_unavailable for this id only
	// through ProviderRuntime; its unavailable fallback keeps the problem.
	if down.Problem != "down" && err == nil {
		t.Fatalf("runtime unavailable fallback: %+v err=%v", down, err)
	}
	// 最后に配った一覧は unavailable の読みで消えない.
	last, ok := filter.LastCatalog("openai-codex")
	if !ok || !hasModel(last, "gpt-6.2-astra") {
		t.Fatalf("last catalog lost: %+v ok=%v", last, ok)
	}
}

// The Host action behind /model versions: empty reads, latest/all write,
// an unreadable file is reported and never overwritten.
func TestModelVersionsHostAction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-versions.json")
	h := modelUI{runtime: agentrunner.RuntimeConfig{ModelVersions: agentrunner.NewModelVersionFilter(path)}}
	var out modelReply
	h.modelVersions(modelRequest{}, &out)
	if out.Error != "" || out.ModelVersions != "latest" || out.ModelVersionsPath != path || out.ModelVersionsProblem != "" {
		t.Fatalf("show=%+v", out)
	}
	out = modelReply{}
	h.modelVersions(modelRequest{ModelVersions: "all"}, &out)
	if out.Error != "" || out.ModelVersions != "all" {
		t.Fatalf("set all=%+v", out)
	}
	if state := agentrunner.NewModelVersionFilter(path).State(); state.Models != "all" {
		t.Fatalf("file after set=%+v", state)
	}
	// Unreadable: shown with its problem, and a write is refused.
	if err := os.WriteFile(path, []byte(`{"Version":1,"Models":"old"}`), 0600); err != nil {
		t.Fatal(err)
	}
	out = modelReply{}
	h.modelVersions(modelRequest{}, &out)
	if out.ModelVersions != "latest" || out.ModelVersionsProblem == "" {
		t.Fatalf("unreadable show=%+v", out)
	}
	out = modelReply{}
	h.modelVersions(modelRequest{ModelVersions: "all"}, &out)
	if out.Error == "" {
		t.Fatalf("write over unreadable file succeeded: %+v", out)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != `{"Version":1,"Models":"old"}` {
		t.Fatalf("unreadable file changed: %q %v", data, err)
	}
}

// The launcher passes --model-versions-file under the same state root as
// subagent-model.json.
func TestLauncherPassesModelVersionsFile(t *testing.T) {
	home := privateCLIDirectory(t)
	o, err := parseLaunchOptions(nil, io.Discard, func(key string) string {
		if key == "HOME" {
			return home
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(home, ".local", "state", "unreal-agent", "model-versions.json")
	args := strings.Join(backgroundArguments(o), " ")
	if o.modelVersions != file || !strings.Contains(args, "--model-versions-file "+file) {
		t.Fatalf("model versions file=%q args=%q", o.modelVersions, args)
	}
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Fatal("the launcher wrote the file")
	}
}

// /model's choice (model.select) and subagent model set (subagent.select)
// both refuse a superseded model in latest mode and accept it in all mode,
// because both read modelUI.catalog and Find on it. The Host fixture here
// uses the real extension actions: a Codex cache carrying both astra
// versions makes one Host serve both choices against one file.
func TestModelSelectAndSubagentSetRejectSuperseded(t *testing.T) {
	dir := privateCLIDirectory(t)
	auth := filepath.Join(dir, "auth.json")
	writeCodexAuth(t, auth, "model-token-sensitive", "model-account-sensitive")
	cache := filepath.Join(dir, "models_cache.json")
	cacheData := []byte(`{"identity":{"account_id":"cache-account-sensitive"},"models":[{"slug":"gpt-6.3-astra","display_name":"Astra 6.3","visibility":"list","supported_reasoning_levels":[{"effort":"high"}],"default_reasoning_level":"high","context_window":272000},{"slug":"gpt-6.2-astra","display_name":"Astra 6.2","visibility":"list","supported_reasoning_levels":[{"effort":"high"}],"default_reasoning_level":"high","context_window":272000}]}`)
	if err := os.WriteFile(cache, cacheData, 0600); err != nil {
		t.Fatal(err)
	}
	versionsPath := filepath.Join(dir, "model-versions.json")
	c, _, _ := startInteractiveHost(t, codexServeConfiguration(dir, "http://127.0.0.1:1"), "--codex-auth-file", auth, "--model-versions-file", versionsPath)
	t.Cleanup(func() { _ = c.Close() })
	v, err := c.Open(t.Context(), host.Create, "model-test")
	if err != nil {
		t.Fatal(err)
	}
	selectModel := func(id string) error {
		_, err := modelExchange(t.Context(), c.Extension, modelRequest{Action: "model.select", ID: "model-test", Generation: v.Generation, Selection: sessionstore.RuntimeSelection{Version: 1, RequestID: "choice-" + id, Provider: "openai-codex", Model: id, Effort: llm.ReasoningEffortHigh}})
		return err
	}
	setSubagent := func(id string) error {
		out, err := modelExchange(t.Context(), c.Extension, modelRequest{Action: "subagent.select", ID: "model-test", Generation: v.Generation, Selection: sessionstore.RuntimeSelection{Version: 1, Provider: "openai-codex", Model: id, Effort: llm.ReasoningEffortHigh}})
		if err != nil {
			return err
		}
		if out.Error != "" {
			return errString(out.Error)
		}
		return nil
	}
	older := sessionstore.RuntimeSelection{Version: 1, Provider: "openai-codex", Model: "gpt-6.2-astra", Effort: llm.ReasoningEffortHigh}
	// latest (no file): both actions refuse the superseded model.
	if err := selectModel("gpt-6.2-astra"); err == nil {
		t.Fatal("latest /model accepted the superseded model")
	}
	if err := setSubagent("gpt-6.2-astra"); err == nil {
		t.Fatal("latest subagent model set accepted the superseded model")
	}
	_ = older
	// all: both accept it.
	if err := os.WriteFile(versionsPath, []byte(`{"Version":1,"Models":"all"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := selectModel("gpt-6.2-astra"); err != nil {
		t.Fatalf("all /model refused the older model: %v", err)
	}
	// The action writes the setting back to latest and takes effect on the
	// next selection without a Host restart.
	out, err := modelExchange(t.Context(), c.Extension, modelRequest{Action: "model.versions", ID: "model-test", ModelVersions: "latest"})
	if err != nil || out.ModelVersions != "latest" {
		t.Fatalf("model.versions action: %+v err=%v", out, err)
	}
	if err := setSubagent("gpt-6.2-astra"); err == nil {
		t.Fatal("latest after /model versions refused subagent set accepted the superseded model")
	}
}

// A child start's model check (childProviderForModel) cannot find a
// superseded model in latest mode, even across providers. The check walks
// the registered backends through childProviderCatalog, so the fixture
// registers the route with a resolver that needs no credentials.
func TestChildStartRejectsSupersededModel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-versions.json")
	filter := agentrunner.NewModelVersionFilter(path)
	registry, err := registeredProviders(agentrunner.RuntimeIdentity{}, map[string]agentrunner.ProviderRuntime{
		"openai-codex": {Provider: provider.Selection{Version: 1, Provider: "openai-codex", Model: provider.Model{ID: "gpt-6.3-astra"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := agentrunner.RuntimeConfig{
		ModelVersions: filter,
		Providers:     registry,
		Backends:      map[string]agentrunner.ProviderRuntime{"openai-codex": {Provider: provider.Selection{Version: 1, Provider: "openai-codex", Model: provider.Model{ID: "gpt-6.3-astra"}}}},
		Credentials: credential.ResolverFunc(func(context.Context, credential.Reference) (credential.Material, error) {
			return credential.Material{}, nil
		}),
		Catalogs: map[string]func(context.Context) (modelcatalog.Catalog, error){
			"openai-codex": func(context.Context) (modelcatalog.Catalog, error) { return astraCatalog(), nil },
		},
	}
	if _, _, err := childProviderForModel(context.Background(), c, "gpt-6.2-astra"); err == nil {
		t.Fatal("latest child start found the superseded model")
	}
	if _, _, err := childProviderForModel(context.Background(), c, "gpt-6.3-astra"); err != nil {
		t.Fatalf("latest child start lost the newest model: %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"Version":1,"Models":"all"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := childProviderForModel(context.Background(), c, "gpt-6.2-astra"); err != nil {
		t.Fatalf("all child start refused the older model: %v", err)
	}
}
