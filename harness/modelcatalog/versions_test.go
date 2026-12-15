package modelcatalog

import (
	"maps"
	"slices"
	"testing"
)

func versionCatalog(ids []string) Catalog {
	models := make([]Model, len(ids))
	for i, id := range ids {
		models[i] = Model{ID: id, Name: id}
	}
	return Catalog{Models: models, Available: true}
}

func versionCatalogIDs(c Catalog) []string {
	ids := make([]string, len(c.Models))
	for i, m := range c.Models {
		ids[i] = m.ID
	}
	return ids
}

func wantVersionCatalogIDs(t *testing.T, c Catalog, want []string) {
	t.Helper()
	if got := versionCatalogIDs(c); !slices.Equal(got, want) {
		t.Fatalf("models = %q, want %q", got, want)
	}
}

func wantSuperseded(t *testing.T, got, want map[string]string) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Fatalf("superseded = %v, want %v", got, want)
	}
}

// 1. How versions compare: [6] < [6,2], 5-5 and 5.5 are the same ([5,5]),
// [1,1] < [2], [1,9] < [1,10], and [2] equals [2,0].
func TestCompareModelVersionsHandCases(t *testing.T) {
	for _, tc := range []struct {
		a, b []int
		want int
	}{
		{[]int{6}, []int{6, 2}, -1},
		{[]int{6, 2}, []int{6}, 1},
		{[]int{5, 5}, []int{5, 5}, 0},
		{[]int{1, 1}, []int{2}, -1},
		{[]int{1, 9}, []int{1, 10}, -1},
		{[]int{2}, []int{2, 0}, 0},
		{[]int{2, 0}, []int{2}, 0},
		{[]int{8}, []int{6, 2}, 1},
	} {
		if got := CompareModelVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareModelVersions(%v, %v) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

// 2, 3 and 11. How tiers split: the version run becomes "*", the letters
// before its digits stay, a date word drops out, and case is ignored.
func TestParseModelVersionTiersAndVersions(t *testing.T) {
	for _, tc := range []struct {
		id      string
		tier    string
		version []int
	}{
		{"gemini-3.8-flash", "gemini-*-flash", []int{3, 8}},
		{"gemini-4", "gemini-*", []int{4}},
		{"gemini-4-flash", "gemini-*-flash", []int{4}},
		{"gemini-4-carbon", "gemini-*-carbon", []int{4}},
		{"mai-code-2", "mai-code-*", []int{2}},
		{"mai-code-2-flash", "mai-code-*-flash", []int{2}},
		{"muse-ember-1.1-free", "muse-ember-*-free", []int{1, 1}},
		{"muse-ember-1.2-free", "muse-ember-*-free", []int{1, 2}},
		{"deepseek-v4.1-flash", "deepseek-v*-flash", []int{4, 1}},
		{"deepseek-v4-pro", "deepseek-v*-pro", []int{4}},
		{"kimi-k2.7-code", "kimi-k*-code", []int{2, 7}},
		{"kimi-k3", "kimi-k*", []int{3}},
		{"hy3", "hy*", []int{3}},
		{"hy4", "hy*", []int{4}},
		{"qwen3.8-max", "qwen*-max", []int{3, 8}},
		{"qwen3.7-plus", "qwen*-plus", []int{3, 7}},
		{"claude-haiku-4-5-20251001", "claude-haiku-*", []int{4, 5}},
		{"claude-opus-4-20250514", "claude-opus-*", []int{4}},
		{"claude-opus-4-5", "claude-opus-*", []int{4, 5}},
		{"GPT-6.2-SOL", "gpt-*-sol", []int{6, 2}},
		{"gpt-6.3-sol", "gpt-*-sol", []int{6, 3}},
		{"longcat-2", "longcat-*", []int{2}},
		{"longcat-2.0", "longcat-*", []int{2, 0}},
		{"claude-haiku-4-5", "claude-haiku-*", []int{4, 5}},
	} {
		tier, version, ok := ParseModelVersion(tc.id)
		if !ok || tier != tc.tier || !slices.Equal(version, tc.version) {
			t.Errorf("ParseModelVersion(%q) = (%q, %v, %v), want (%q, %v, true)", tc.id, tier, version, ok, tc.tier, tc.version)
		}
	}
}

// 4. Unreadable IDs: no version run, or more than one run.
func TestParseModelVersionUnreadableIDs(t *testing.T) {
	for _, id := range []string{"opus", "gpt-4o", "auto", "a-1-b-2"} {
		if tier, version, ok := ParseModelVersion(id); ok {
			t.Errorf("ParseModelVersion(%q) = (%q, %v, true), want unreadable", id, tier, version)
		}
	}
}

// 2, 4, 8 and 9 through whole catalogs: same-tier older versions go,
// different tiers and unreadable IDs stay, and equal versions both stay.
func TestSupersededModelsTiersDatesAndUnreadable(t *testing.T) {
	for _, tc := range []struct {
		name           string
		ids            []string
		wantLeft       []string
		wantSuperseded map[string]string
	}{
		{
			"flash4 supersedes flash3.8",
			[]string{"gemini-3.8-flash", "gemini-4-flash"},
			[]string{"gemini-4-flash"},
			map[string]string{"gemini-3.8-flash": "gemini-4-flash"},
		},
		{
			"flash3.8 alone stays",
			[]string{"gemini-3.8-flash"},
			[]string{"gemini-3.8-flash"},
			nil,
		},
		{
			"carbon is a different tier from flash",
			[]string{"gemini-4-carbon", "gemini-4-flash", "gemini-3.8-flash"},
			[]string{"gemini-4-carbon", "gemini-4-flash"},
			map[string]string{"gemini-3.8-flash": "gemini-4-flash"},
		},
		{
			"mai-code-2 and mai-code-2-flash are different tiers",
			[]string{"mai-code-2", "mai-code-2-flash"},
			[]string{"mai-code-2", "mai-code-2-flash"},
			nil,
		},
		{
			"muse-ember 1.1 goes to 1.2",
			[]string{"muse-ember-1.1-free", "muse-ember-1.2-free"},
			[]string{"muse-ember-1.2-free"},
			map[string]string{"muse-ember-1.1-free": "muse-ember-1.2-free"},
		},
		{
			"deepseek flash and pro are different tiers",
			[]string{"deepseek-v4.1-flash", "deepseek-v4-pro"},
			[]string{"deepseek-v4.1-flash", "deepseek-v4-pro"},
			nil,
		},
		{
			"kimi code and plain k3 are different tiers",
			[]string{"kimi-k2.7-code", "kimi-k3"},
			[]string{"kimi-k2.7-code", "kimi-k3"},
			nil,
		},
		{
			"hy3 goes to hy4",
			[]string{"hy3", "hy4"},
			[]string{"hy4"},
			map[string]string{"hy3": "hy4"},
		},
		{
			"qwen max and plus are different tiers",
			[]string{"qwen3.8-max", "qwen3.7-plus"},
			[]string{"qwen3.8-max", "qwen3.7-plus"},
			nil,
		},
		{
			"dated haiku 4.5 goes to haiku 5.5",
			[]string{"claude-haiku-4-5-20251001", "claude-haiku-5-5"},
			[]string{"claude-haiku-5-5"},
			map[string]string{"claude-haiku-4-5-20251001": "claude-haiku-5-5"},
		},
		{
			"unreadable IDs never go",
			[]string{"opus", "gpt-4o", "auto", "a-1-b-2"},
			[]string{"opus", "gpt-4o", "auto", "a-1-b-2"},
			nil,
		},
		{
			"equal versions both stay",
			[]string{"longcat-2", "longcat-2.0"},
			[]string{"longcat-2", "longcat-2.0"},
			nil,
		},
		{
			"dated and undated equal versions both stay",
			[]string{"claude-haiku-4-5", "claude-haiku-4-5-20251001"},
			[]string{"claude-haiku-4-5", "claude-haiku-4-5-20251001"},
			nil,
		},
		{
			"case does not split a tier",
			[]string{"GPT-6.2-SOL", "gpt-6.3-sol"},
			[]string{"gpt-6.3-sol"},
			map[string]string{"GPT-6.2-SOL": "gpt-6.3-sol"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := versionCatalog(tc.ids)
			wantSuperseded(t, SupersededModels(c), tc.wantSuperseded)
			wantVersionCatalogIDs(t, ApplyModelVersions(c, false), tc.wantLeft)
		})
	}
}

// 5. Aliases: an unreadable ID whose ResolvedModel is readable stays and
// counts at the resolved version; the replacement prefers a readable model
// at the newest version.
func TestSupersededModelsAliases(t *testing.T) {
	aliasOnly := Catalog{Available: true, Models: []Model{
		{ID: "opus", ResolvedModel: "claude-opus-5-5"},
		{ID: "claude-opus-5"},
		{ID: "claude-opus-4-8"},
	}}
	wantSuperseded(t, SupersededModels(aliasOnly), map[string]string{
		"claude-opus-5":   "opus",
		"claude-opus-4-8": "opus",
	})
	wantVersionCatalogIDs(t, ApplyModelVersions(aliasOnly, false), []string{"opus"})

	withReadable := Catalog{Available: true, Models: []Model{
		{ID: "opus", ResolvedModel: "claude-opus-5-5"},
		{ID: "claude-opus-5-5"},
		{ID: "claude-opus-5"},
	}}
	wantSuperseded(t, SupersededModels(withReadable), map[string]string{
		"claude-opus-5": "claude-opus-5-5",
	})
	wantVersionCatalogIDs(t, ApplyModelVersions(withReadable, false), []string{"opus", "claude-opus-5-5"})
}

// 6. The 12/14 ChatGPT catalog: 9 go to 4.
func TestApplyModelVersionsChatGPT20261214(t *testing.T) {
	c := versionCatalog([]string{
		"gpt-6.3-astra", "gpt-6.2-astra", "gpt-6-astra",
		"gpt-6.2-sol", "gpt-6.1-sol", "gpt-6-sol",
		"gpt-6.1-terra", "gpt-6-luna", "gpt-5.6-luna",
	})
	latest := ApplyModelVersions(c, false)
	wantVersionCatalogIDs(t, latest, []string{"gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.1-terra", "gpt-6-luna"})
	wantSuperseded(t, latest.Superseded, map[string]string{
		"gpt-6.2-astra": "gpt-6.3-astra",
		"gpt-6-astra":   "gpt-6.3-astra",
		"gpt-6.1-sol":   "gpt-6.2-sol",
		"gpt-6-sol":     "gpt-6.2-sol",
		"gpt-5.6-luna":  "gpt-6-luna",
	})
}

// 6. The 12/14 Claude catalog: 13 go to 4.
func TestApplyModelVersionsClaude20261214(t *testing.T) {
	c := versionCatalog([]string{
		"claude-opus-5-5", "claude-opus-5", "claude-opus-4-8", "claude-opus-4-7", "claude-opus-4-6",
		"claude-sonnet-5-5", "claude-sonnet-5", "claude-sonnet-4-6",
		"claude-haiku-5-5", "claude-haiku-4-5-20251001",
		"claude-fable-5-2", "claude-fable-5-1", "claude-fable-5",
	})
	latest := ApplyModelVersions(c, false)
	wantVersionCatalogIDs(t, latest, []string{
		"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "claude-fable-5-2",
	})
	wantSuperseded(t, latest.Superseded, map[string]string{
		"claude-opus-5":             "claude-opus-5-5",
		"claude-opus-4-8":           "claude-opus-5-5",
		"claude-opus-4-7":           "claude-opus-5-5",
		"claude-opus-4-6":           "claude-opus-5-5",
		"claude-sonnet-5":           "claude-sonnet-5-5",
		"claude-sonnet-4-6":         "claude-sonnet-5-5",
		"claude-haiku-4-5-20251001": "claude-haiku-5-5",
		"claude-fable-5-1":          "claude-fable-5-2",
		"claude-fable-5":            "claude-fable-5-2",
	})
}

// 6. The 12/14 Copilot catalog, built for this test: 26 synthetic entries go
// to 16.
func TestApplyModelVersionsCopilotSynthetic20261214(t *testing.T) {
	c := versionCatalog([]string{
		// synthetic: the 16 that stay
		"claude-opus-5.5", "claude-sonnet-5.5", "claude-haiku-5.5",
		"gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.1-terra", "gpt-6-luna", "gpt-5.3-codex",
		"gemini-4-carbon", "gemini-4-neon", "gemini-4-hydrogen", "gemini-4-argon", "gemini-3.8-flash",
		"grok-4.7", "mai-code-2", "mai-code-2-flash",
		// synthetic: the 10 that go
		"claude-opus-5", "claude-opus-4.8", "claude-sonnet-5", "claude-haiku-4.5",
		"gpt-6.2-astra", "gpt-6-astra", "gpt-6.1-sol", "gpt-6-sol", "gpt-5.6-sol", "gpt-5.6-luna",
	})
	latest := ApplyModelVersions(c, false)
	wantVersionCatalogIDs(t, latest, []string{
		"claude-opus-5.5", "claude-sonnet-5.5", "claude-haiku-5.5",
		"gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.1-terra", "gpt-6-luna", "gpt-5.3-codex",
		"gemini-4-carbon", "gemini-4-neon", "gemini-4-hydrogen", "gemini-4-argon", "gemini-3.8-flash",
		"grok-4.7", "mai-code-2", "mai-code-2-flash",
	})
	wantSuperseded(t, latest.Superseded, map[string]string{
		"claude-opus-5":    "claude-opus-5.5",
		"claude-opus-4.8":  "claude-opus-5.5",
		"claude-sonnet-5":  "claude-sonnet-5.5",
		"claude-haiku-4.5": "claude-haiku-5.5",
		"gpt-6.2-astra":    "gpt-6.3-astra",
		"gpt-6-astra":      "gpt-6.3-astra",
		"gpt-6.1-sol":      "gpt-6.2-sol",
		"gpt-6-sol":        "gpt-6.2-sol",
		"gpt-5.6-sol":      "gpt-6.2-sol",
		"gpt-5.6-luna":     "gpt-6-luna",
	})
}

// 7. The recorded Copilot list (harness/llm/clients/copilotagent/testdata/
// models.json) through selectableModels leaves these 6; their IDs are
// written out here by hand because that package imports this one. All six
// are the only version in their tier, so all six stay.
func TestApplyModelVersionsCopilotRecordedList(t *testing.T) {
	c := versionCatalog([]string{
		"claude-sonnet-5.5", "claude-haiku-4.5", "gpt-6.2-sol",
		"gpt-6-luna", "mai-code-2-flash", "grok-4.7",
	})
	latest := ApplyModelVersions(c, false)
	wantVersionCatalogIDs(t, latest, []string{
		"claude-sonnet-5.5", "claude-haiku-4.5", "gpt-6.2-sol",
		"gpt-6-luna", "mai-code-2-flash", "grok-4.7",
	})
	if len(latest.Superseded) != 0 {
		t.Fatalf("superseded = %v, want none", latest.Superseded)
	}
}

// 7. The recorded OpenCode Go list through the test allowlist: 24 offered,
// 21 stay. Hand-derived: glm-5.2 -> glm-5.3 (glm-* 5.2 < 5.3),
// gpt-5.6-luna -> gpt-6-luna (gpt-*-luna 5.6 < 6), hy3 -> hy4 (hy* 3 < 4);
// every other offered model is alone in its tier (suffixes such as -flash,
// -pro, -max, -plus and -preview keep tiers apart).
func TestApplyModelVersionsOpenCodeGoRecordedList(t *testing.T) {
	c := ParseOpenCodeGo(openCodeGoList20261105(t), openCodeGoOffered20261105)
	if !c.Available {
		t.Fatalf("catalog unavailable: %s", c.ProblemCode)
	}
	latest := ApplyModelVersions(c, false)
	wantVersionCatalogIDs(t, latest, []string{
		"deepseek-v4.1-flash", "deepseek-v4-pro", "glm-5.3", "grok-4.7", "glm-5.3-flash",
		"gpt-6-luna", "claude-haiku-5-5", "hy4-preview", "kimi-k2.7-code", "kimi-k3",
		"mimo-v2.6-pro", "minimax-m3", "minimax-m3.1-flash", "longcat-2.0", "step-5-preview",
		"qwen3.8-max", "qwen3.8-flash", "qwen3.7-plus", "kimi-k3.1-pro", "gemini-4-argon", "hy4",
	})
	wantSuperseded(t, latest.Superseded, map[string]string{
		"glm-5.2":      "glm-5.3",
		"gpt-5.6-luna": "gpt-6-luna",
		"hy3":          "hy4",
	})
}

// 10. ApplyModelVersions: latest hides superseded models from Find and
// FindSelection, all keeps them while still recording Superseded, an
// unavailable catalog is left alone, and the input catalog is untouched.
func TestApplyModelVersionsLatestAllAndUnavailable(t *testing.T) {
	c := versionCatalog([]string{"gpt-6.1-sol", "gpt-6.2-sol", "gpt-6-luna"})
	before := versionCatalogIDs(c)

	latest := ApplyModelVersions(c, false)
	if _, err := latest.Find("gpt-6.1-sol"); err == nil {
		t.Fatal("Find located a superseded model in latest mode")
	}
	if _, err := latest.FindSelection("gpt-6.1-sol"); err == nil {
		t.Fatal("FindSelection located a superseded model in latest mode")
	}
	if _, err := latest.FindSelection("gpt-6.2-sol"); err != nil {
		t.Fatal("FindSelection lost the newest model", err)
	}
	wantSuperseded(t, latest.Superseded, map[string]string{"gpt-6.1-sol": "gpt-6.2-sol"})

	all := ApplyModelVersions(c, true)
	wantVersionCatalogIDs(t, all, []string{"gpt-6.1-sol", "gpt-6.2-sol", "gpt-6-luna"})
	if _, err := all.Find("gpt-6.1-sol"); err != nil {
		t.Fatal("Find lost a superseded model in all mode", err)
	}
	wantSuperseded(t, all.Superseded, map[string]string{"gpt-6.1-sol": "gpt-6.2-sol"})

	if got := versionCatalogIDs(c); !slices.Equal(got, before) {
		t.Fatalf("input catalog changed: %q, want %q", got, before)
	}
	if c.Superseded != nil {
		t.Fatal("input catalog gained a Superseded map")
	}
	latest.Models[0].ID = "changed"
	if c.Models[0].ID != "gpt-6.1-sol" || versionCatalogIDs(c)[0] != "gpt-6.1-sol" {
		t.Fatal("editing the returned catalog changed the input")
	}

	unavailable := Catalog{Available: false, Problem: "catalog unavailable", Models: []Model{
		{ID: "gpt-6.1-sol"}, {ID: "gpt-6.2-sol"},
	}}
	for _, allMode := range []bool{false, true} {
		got := ApplyModelVersions(unavailable, allMode)
		wantVersionCatalogIDs(t, got, []string{"gpt-6.1-sol", "gpt-6.2-sol"})
		if got.Available || len(got.Superseded) != 0 || got.Problem != "catalog unavailable" {
			t.Fatalf("unavailable catalog changed (all=%v): %+v", allMode, got)
		}
	}
	if superseded := SupersededModels(unavailable); len(superseded) != 0 {
		t.Fatalf("superseded for an unavailable catalog = %v, want none", superseded)
	}
}
