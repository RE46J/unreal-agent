//go:build linux || darwin

package main

import (
	"encoding/json/v2"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/orchestration"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

func TestPurposeReviewMembershipTracksRootEdits(t *testing.T) {
	dir := t.TempDir()
	scope := subagentModelScope{defaultFile: filepath.Join(dir, "roles.json"), sessionDirectory: dir}
	cfg, err := scope.purposes(t.Context(), "designer")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Purposes = append(cfg.Purposes, purposeDefinition{ID: "expert", Name: "難件", Role: "worker"})
	cfg.Reviews = []orchestration.Review{
		{Name: "小", Members: []string{"implementation-lead"}},
		{Name: "中", Members: []string{"implementation-lead", "main", "expert"}},
		{Name: "本人", Members: []string{"main"}},
	}
	cfg, err = scope.savePurposes("designer", cfg)
	if err != nil {
		t.Fatal(err)
	}
	lead := scope
	lead.parent = "designer"
	source := subagent.PurposeSource(lead.childPurposes)
	read := func() map[string][]subagent.PurposeReview {
		t.Helper()
		raw, err := source.DescribePurposes(t.Context(), "another", map[string]subagent.Template{"worker-medium": {}, "lead": {}})
		if err != nil {
			t.Fatal(err)
		}
		var rows []struct {
			ID      string                   `json:"purpose_id"`
			Reviews []subagent.PurposeReview `json:"reviews"`
		}
		if err := json.Unmarshal([]byte(raw), &rows); err != nil {
			t.Fatal(err)
		}
		result := map[string][]subagent.PurposeReview{}
		for _, row := range rows {
			if row.ID == "main" {
				t.Fatal("root exposed as a delegable purpose")
			}
			if len(row.Reviews) != 0 {
				result[row.ID] = row.Reviews
			}
		}
		return result
	}
	impl := subagent.ReviewMember{ID: "implementation-lead", Name: cfg.Purposes[1].Name}
	small := subagent.PurposeReview{Name: "小", Members: []subagent.ReviewMember{impl}}
	medium := subagent.PurposeReview{Name: "中", Members: []subagent.ReviewMember{impl, {ID: "main", Name: cfg.Purposes[0].Name}, {ID: "expert", Name: "難件"}}}
	want := map[string][]subagent.PurposeReview{"implementation-lead": {small, medium}, "expert": {medium}}
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("wrong groups %#v", got)
	}
	cfg.Purposes[0].Name = "設計統括・改"
	cfg.Purposes[len(cfg.Purposes)-1].Name = "難件・高級"
	cfg.Reviews = cfg.Reviews[1:]
	if _, err := scope.savePurposes("designer", cfg); err != nil {
		t.Fatal(err)
	}
	medium.Members[1].Name = "設計統括・改"
	medium.Members[2].Name = "難件・高級"
	want["implementation-lead"] = []subagent.PurposeReview{medium}
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("stale group after rename or deletion %#v", got)
	}
}

func TestPurposeParentScopeAndFallbackSelection(t *testing.T) {
	dir := t.TempDir()
	root := subagentModelScope{defaultFile: filepath.Join(dir, "roles.json"), sessionDirectory: dir}
	cfg, err := root.purposes(t.Context(), "root")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Purposes = append(cfg.Purposes,
		purposeDefinition{ID: "qa", Name: "検証", Role: "lead", Parents: []string{"main"}, MaxActive: 4},
		purposeDefinition{ID: "build", Name: "製造", Role: "worker", Parents: []string{"qa"}, MaxActive: 8, MaxPerParent: 2,
			Candidates: []orchestration.Choice{
				{Provider: "p", Model: "primary", AllowFallback: true},
				{Provider: "p", Model: "backup-1", Effort: "high", AllowFallback: true},
				{Provider: "p", Model: "manual"},
				{Provider: "q", Model: "backup-2", AllowFallback: true},
			}},
		purposeDefinition{ID: "direct", Name: "監査", Role: "worker", Parents: []string{"main"}},
	)
	if _, err := root.savePurposes("root", cfg); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		parent              string
		canBuild, canDirect bool
	}{
		{"main", false, true}, {"qa", true, false}, {"implementation-lead", false, false}, {"", false, false},
	} {
		s := root
		templates := map[string]subagent.Template{"worker-medium": {}}
		owner := session.ID("root")
		if tc.parent == "main" {
			templates["lead"] = subagent.Template{}
		} else {
			s.parent, s.parentPurpose = owner, tc.parent
			owner = "nested"
		}
		source := subagent.PurposeSource(s.childPurposes)
		list, err := source.DescribePurposes(t.Context(), owner, templates)
		if err != nil || strings.Contains(list, "backup") || strings.Contains(list, `"purpose_id":"build"`) != tc.canBuild || strings.Contains(list, `"purpose_id":"direct"`) != tc.canDirect {
			t.Fatalf("%q: %s %v", tc.parent, list, err)
		}
		for id, can := range map[string]bool{"build": tc.canBuild, "direct": tc.canDirect} {
			opts := subagent.StartOptions{Purposes: source, PurposeID: id}
			for _, tpl := range []string{"*", "worker-medium"} {
				_, base, err := opts.ResolveStart(t.Context(), owner, templates, tpl)
				if !can {
					var r *subagent.RuntimeError
					if !errors.As(err, &r) || r.Code != "purpose_parent_mismatch" || r.Hint == "" {
						t.Fatal(tc.parent, id, tpl, err)
					}
					continue
				}
				if err != nil {
					t.Fatal(tc.parent, id, tpl, err)
				}
				if id != "build" {
					continue
				}
				if !strings.Contains(list, `"parents":["qa"]`) || !strings.Contains(list, `"max_active":8`) || !strings.Contains(list, `"max_per_parent":2`) {
					t.Fatal(list)
				}
				expected := []subagent.PurposeCandidate{{Provider: "p", Model: "backup-1", Effort: "high"}, {Provider: "q", Model: "backup-2"}}
				if base.PurposeChoice == nil || base.PurposeChoice.Model != "primary" || !reflect.DeepEqual(base.PurposeFallbacks, expected) || base.PurposeMaxActive != 8 || base.PurposeMaxPerParent != 2 {
					t.Fatalf("wrong policy: %+v", base)
				}
				if hint := base.PurposeError(&subagent.RuntimeError{Code: "invalid_model"}, nil).Error(); !strings.Contains(hint, "p/manual") || strings.Contains(hint, "backup-1") {
					t.Fatal(hint)
				}
			}
		}
	}
}
