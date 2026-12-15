package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/copilotagent"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
)

// copilotBinary finds the Copilot CLI the user signed in with: a configured
// path first, then PATH, then the launcher's location under $HOME.
func copilotBinary(config serveConfiguration, getenv func(string) string) (string, error) {
	if p, ok := config.Providers[copilotagent.ProviderID]; ok && p.Copilot != nil {
		return p.Copilot.Binary, nil
	}
	if config.Runtime.Provider.Provider == copilotagent.ProviderID && config.Runtime.Copilot != nil {
		return config.Runtime.Copilot.Binary, nil
	}
	candidates := []string{}
	for _, dir := range filepath.SplitList(getenv("PATH")) {
		if filepath.IsAbs(dir) {
			candidates = append(candidates, filepath.Join(dir, "copilot"))
		}
	}
	if home := getenv("HOME"); filepath.IsAbs(home) {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", "copilot"))
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", &copilotagent.Error{Code: "cli_missing", Message: "install the GitHub Copilot CLI and sign in by running copilot login"}
}

// discoverCopilotAgent registers the Copilot route when the CLI is signed in.
// Discovery reads the CLI's login and model list only; it starts no
// conversation and makes no model request (U21, U32).
func discoverCopilotAgent(ctx context.Context, config serveConfiguration, getenv func(string) string) (agentrunner.ProviderRuntime, error) {
	binary, err := copilotBinary(config, getenv)
	if err != nil {
		return agentrunner.ProviderRuntime{}, err
	}
	catalog, account, err := copilotagent.Discover(ctx, binary, nil)
	if err != nil {
		return agentrunner.ProviderRuntime{}, err
	}
	if !account.Authenticated {
		return agentrunner.ProviderRuntime{}, copilotSignIn()
	}
	model, err := initialCatalogModel(catalog, "")
	if err != nil {
		return agentrunner.ProviderRuntime{}, err
	}
	return agentrunner.ProviderRuntime{Provider: provider.Selection{Version: 1, Provider: copilotagent.ProviderID, Model: provider.Model{ID: model.ID}, Auth: credential.Reference{Provider: copilotagent.ProviderID, Method: credential.OAuth, ID: "external-copilot-cli"}, MaxAttempts: 2, Source: "Copilot CLI models.list"}, ReasoningEffort: model.DefaultEffort, Copilot: &copilotagent.Config{Binary: binary}}, nil
}

func copilotSignIn() error {
	return &copilotagent.Error{Code: "external_reauth_required", Message: "sign in to the GitHub Copilot CLI: run `copilot login`, then /model refresh"}
}

// copilotCatalog serves /model from the CLI's models.list, read at most once a
// minute.
type copilotCatalog struct {
	binary string
	mu     sync.Mutex
	at     time.Time
	result modelcatalog.Catalog
	err    error
}

func (c *copilotCatalog) read(ctx context.Context, refresh bool) (modelcatalog.Catalog, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if refresh || c.at.IsZero() || time.Since(c.at) > time.Minute {
		catalog, account, err := copilotagent.Discover(ctx, c.binary, nil)
		if err == nil && !account.Authenticated {
			err = copilotSignIn()
		}
		c.result, c.err, c.at = catalog, err, time.Now()
	}
	return c.result.Clone(), c.err
}

func (c *copilotCatalog) check(ctx context.Context) error {
	_, err := c.read(ctx, false)
	return err
}

// discoverCopilotInBackground looks for a signed-in Copilot CLI once beside the
// serving Host, so that starting neither waits for the CLI nor leaves the route
// unknown for the whole run (U15, U21). It registers what /model's refresh
// registers: the route with the CLI's own login and its models.list. A recorded
// route already serves its catalog, and the user's /model refresh re-runs the
// same discovery on demand. ctx is the Host's, so stopping the Host also stops
// the CLI this started. The returned wait joins the search; it is nil when
// nothing was started.
//
// While the search runs, the route is marked as being looked for: a child start
// or a selection that arrives meanwhile waits for this search's end (or for
// ctx) instead of failing on a route that is about to be registered. A search
// that ends without a route records its closed reason, so /model lists the
// connection with that reason.
func discoverCopilotInBackground(ctx context.Context, config serveConfiguration, live *agentrunner.DiscoveredBackends, getenv func(string) string, diagnostics io.Writer) func() {
	if live == nil || copilotRecorded(config) {
		return nil
	}
	done := make(chan struct{})
	end := live.BeginSearch(copilotagent.ProviderID)
	go func() {
		defer close(done)
		defer end()
		runtime, err := discoverCopilotAgent(ctx, config, getenv)
		if err != nil {
			if ctx.Err() == nil {
				live.Fail(copilotagent.ProviderID, providerFailureReason(err, false))
				if diagnostics != nil {
					fmt.Fprintln(diagnostics, copilotagent.ProviderID+": "+gateway.SafeReason(err.Error()))
				}
			}
			return
		}
		catalog := &copilotCatalog{binary: runtime.Copilot.Binary}
		live.Register(agentrunner.DiscoveredBackend{Runtime: runtime, Catalog: catalog.read, Check: catalog.check})
	}()
	return func() { <-done }
}

// copilotRecorded reports whether a Session's runtime or the configuration
// already names the Copilot CLI: it is then used as recorded, not looked for.
func copilotRecorded(config serveConfiguration) bool {
	if config.Runtime.Provider.Provider == copilotagent.ProviderID && config.Runtime.Copilot != nil {
		return true
	}
	p, ok := config.Providers[copilotagent.ProviderID]
	return ok && p.Copilot != nil
}
