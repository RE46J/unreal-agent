//go:build linux || darwin

package main

import (
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm/clients/copilotagent"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
)

// listedRoutes drops a Copilot row that only explains why the CLI route is
// unusable. /model lists a route whose search ended without it, with its closed
// reason and hint (U21); the Copilot tests assert that row, and the other
// tests assert the routes they configured. A row that appears without a reason
// and hint is a defect, not something to skip.
func listedRoutes(t *testing.T, providers []modelcatalog.Provider) []modelcatalog.Provider {
	t.Helper()
	out := make([]modelcatalog.Provider, 0, len(providers))
	for _, p := range providers {
		if p.ID == copilotagent.ProviderID && p.Availability != "available" {
			if p.Reason == "" || p.Reason.ProviderHint(p.ID) == "" || len(p.Catalog.Models) != 0 {
				t.Fatalf("the Copilot route's row is unexplained: %+v", p)
			}
			continue
		}
		out = append(out, p)
	}
	return out
}
