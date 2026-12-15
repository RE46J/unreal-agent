package contextbuilder

import (
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// A child role rebuilds at the configured W with the configured ratio, and the
// main Session keeps the common policy. Both come from the same resolution the
// recorded policy uses.
func TestWindowUsesChildRoleDefaultWithEveryProvider(t *testing.T) {
	for _, provider := range []string{"claude", "openai-codex", "opencode-go"} {
		f := newContextFixture(t, provider, contextengine.Config{})
		f.b.SetContextPolicy(nil, "lead")
		f.b.SetContextRuntime(sessionstore.RuntimeSelection{Provider: provider, Model: "synthetic-model"}, true)
		f.user(t, "active", "Continue work")
		var records []sessionstore.ContextRecord
		if err := f.b.PrepareContext(t.Context(), windowRecorder(t, f, &records), true); err != nil {
			t.Fatal(err)
		}
		if len(records) != 1 || records[0].Policy == nil || records[0].Policy.Role != "lead" {
			t.Fatalf("%s: role not recorded at rebuild: %+v", provider, records)
		}
		w := records[0].Window
		if w.ThresholdTokens != 170_000 || w.RebuildTargetTokens != 50_000 || w.L2TargetTokens != 5_000 {
			t.Fatalf("%s: child role window = %+v", provider, w)
		}
		if policy := records[0].Policy.ForProvider(provider); policy.WindowThresholdTokens != 170_000 ||
			policy.PostRebuildRatio != contextengine.ChildRoleRebuildRatio {
			t.Fatalf("%s: recorded child policy = %+v", provider, policy)
		}
	}
	// The main Session from the same configuration keeps W 200,000 and 0.5.
	for _, provider := range []string{"claude", "openai-codex", "opencode-go"} {
		f := newContextFixture(t, provider, contextengine.Config{})
		f.user(t, "active", "Continue work")
		var records []sessionstore.ContextRecord
		if err := f.b.PrepareContext(t.Context(), windowRecorder(t, f, &records), true); err != nil {
			t.Fatal(err)
		}
		if len(records) != 1 || records[0].Policy == nil || records[0].Policy.Role != "" ||
			records[0].Window.ThresholdTokens != 200_000 || records[0].Window.RebuildTargetTokens != 100_000 {
			t.Fatalf("%s: main window = %+v", provider, records)
		}
	}
}
