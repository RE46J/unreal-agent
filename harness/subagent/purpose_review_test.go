package subagent_test

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/session"
	sub "github.com/unreallabsai/unreal-agent/harness/subagent"
)

func TestPurposeReviewDiscoveryRespectsDelegationScope(t *testing.T) {
	reviewer := sub.Purpose{ID: "expert", Name: "難件", Role: "worker", First: &sub.PurposeCandidate{Provider: "not-listed", Model: "private"}}
	source := sub.PurposeSource(func(context.Context, session.ID) ([]sub.Purpose, error) {
		return []sub.Purpose{{ID: "lead", Role: "lead", Name: "実装統括"}, reviewer}, nil
	})
	allowed := map[string]sub.Template{"worker-medium": {}}
	plain, err := source.DescribePurposes(t.Context(), "lead", allowed)
	if err != nil || plain != `[{"purpose_id":"expert","role":"worker","name":"難件"}]` {
		t.Fatal(plain, err)
	}
	reviewer.Reviews = []sub.PurposeReview{{Name: "中", Members: []sub.ReviewMember{{ID: "lead", Name: "実装統括"}, {ID: "main", Name: "設計統括"}, {ID: "expert", Name: "難件"}}}}
	actual, err := source.DescribePurposes(t.Context(), "lead", allowed)
	if err != nil || !strings.Contains(actual, `"reviews":[{"name":"中","members":[{"purpose_id":"lead","name":"実装統括"},{"purpose_id":"main","name":"設計統括"},{"purpose_id":"expert","name":"難件"}]}]`) || strings.Contains(actual, `"role":"lead"`) || strings.Contains(actual, "private") {
		t.Fatal(actual, err)
	}
	for _, id := range []string{"lead", "main", "中"} {
		options := sub.StartOptions{PurposeID: id, Purposes: source}
		if _, _, err := options.ResolveStart(t.Context(), "lead", allowed, "*"); err == nil {
			t.Fatalf("review granted extra delegation for %s", id)
		}
	}
	opts := sub.StartOptions{PurposeID: "expert", Purposes: source}
	name, template, err := opts.ResolveStart(t.Context(), "lead", allowed, "*")
	if err != nil || name != "worker-medium" || template.PurposeChoice != reviewer.First {
		t.Fatalf("review changed normal selection %v %v", name, err)
	}
}

func TestPurposePolicySnapshotAndFallbackPrivacy(t *testing.T) {
	role := sub.Purpose{ID: "build", Role: "worker", Name: "実装", CallerPurpose: "qa", Parents: []string{"qa"}, MaxActive: 8, MaxPerParent: 2, Fallbacks: []sub.PurposeCandidate{{Provider: "test", Model: "fallback-1"}}}
	source := sub.PurposeSource(func(context.Context, session.ID) ([]sub.Purpose, error) { return []sub.Purpose{role}, nil })
	templates := map[string]sub.Template{"worker": {}}
	opts := sub.StartOptions{PurposeID: "build", Purposes: source}
	_, chosen, err := opts.ResolveStart(t.Context(), "lead", templates, "*")
	if err != nil {
		t.Fatal(err)
	}
	role.Fallbacks[0].Model = "changed"
	if len(chosen.PurposeFallbacks) != 1 || chosen.PurposeFallbacks[0].Model != "fallback-1" {
		t.Fatalf("allowlist lost or silently changed: %+v", chosen.PurposeFallbacks)
	}
	raw, err := json.Marshal(chosen)
	if err != nil || strings.Contains(string(raw), "fallback-1") {
		t.Fatal(string(raw), err)
	}
	var stored sub.Template
	if err := json.Unmarshal(raw, &stored, json.RejectUnknownMembers(true)); err != nil || stored.PurposeMaxActive != 8 || stored.PurposeMaxPerParent != 2 || len(stored.PurposeFallbacks) != 0 {
		t.Fatalf("invalid replay of settings: %s %v", raw, err)
	}
}

func TestPurposePlanRejectsNegativeOrUnboundLimits(t *testing.T) {
	cfg := &sub.Template{Workspace: t.TempDir(), Runtime: []byte(`{}`), PurposeID: "build", PurposeMaxActive: 8, PurposeMaxPerParent: 2}
	plan := sub.Plan{Version: 1, ParentID: "parent", Template: "worker", Action: "start", Configuration: cfg}
	if err := plan.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []struct {
		purpose          string
		total, perParent int
	}{
		{"build", -1, 2}, {"build", 8, -1}, {"", 8, 0}, {"", 0, 2},
	} {
		cfg.PurposeID, cfg.PurposeMaxActive, cfg.PurposeMaxPerParent = invalid.purpose, invalid.total, invalid.perParent
		if plan.Validate() == nil {
			t.Fatal("invalid limits accepted", invalid)
		}
	}
}
