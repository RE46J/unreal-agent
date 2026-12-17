package orchestration

import (
	"bytes"
	"encoding/json/v2"
	"reflect"
	"testing"
)

func TestReviewConfigV1RoundTripAndClone(t *testing.T) {
	old := []byte(`{"Version":1,"Revision":3,"Purposes":[{"ID":"main","Name":"設計統括","Role":"main"}]}`)
	var cfg Config
	if err := json.Unmarshal(old, &cfg, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(cfg)
	if err != nil || !bytes.Equal(raw, old) {
		t.Fatalf("old settings changed: %s %v", raw, err)
	}
	cfg.Purposes = append(cfg.Purposes,
		Purpose{ID: "logic", Role: "worker", Name: "仕様"},
		Purpose{ID: "tests", Role: "worker", Name: "試験"})
	cfg.Reviews = []Review{{Name: "軽微", Members: []string{"main"}}, {Name: "大規模", Members: []string{"tests", "main", "logic"}}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var saved Config
	if err := json.Unmarshal(raw, &saved, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	edited := cfg.Clone()
	edited.Reviews[0].Name = "名称変更"
	edited.Reviews[1].Members[0] = "main"
	if !reflect.DeepEqual(cfg, saved) {
		t.Fatal("draft leaked into the original or a member's identity or order changed")
	}
}

func TestReviewConfigRejectsBadGroups(t *testing.T) {
	cfg := Config{Version: 1, Purposes: []Purpose{
		{ID: "main", Name: "設計統括", Role: "main"},
		{ID: "lead", Name: "実装統括", Role: "lead"},
		{ID: "retired", Name: "廃止", Role: "worker", Disabled: true},
	}}
	for label, r := range map[string]Review{
		"empty name":     {Name: "", Members: []string{"main"}},
		"blank name":     {Name: "　", Members: []string{"main"}},
		"padded name":    {Name: " 中", Members: []string{"main"}},
		"control":        {Name: "大\n規模", Members: []string{"main"}},
		"duplicate name": {Name: "PR", Members: []string{"main"}},
		"missing member": {Name: "中"},
		"duplicate id":   {Name: "中", Members: []string{"main", "lead", "main"}},
		"unknown":        {Name: "中", Members: []string{"new"}},
		"empty id":       {Name: "中", Members: []string{""}},
		"name as id":     {Name: "中", Members: []string{"実装統括"}},
		"disabled":       {Name: "中", Members: []string{"lead", "retired"}},
	} {
		cfg.Reviews = []Review{{Name: "pr", Members: []string{"lead"}}, r}
		if cfg.Validate() == nil {
			t.Errorf("accepted %s", label)
		}
	}
}

func TestPurposePolicyValidationAndClone(t *testing.T) {
	good := Config{Version: 1, Purposes: []Purpose{
		{ID: "build", Name: "実装", Role: "worker", Parents: []string{"verify", "main"}, MaxActive: 8, MaxPerParent: 2},
		{ID: "verify", Name: "検証", Role: "lead", Parents: []string{"main"}, MaxActive: 4},
		{ID: "main", Name: "設計", Role: "main", Candidates: []Choice{{Provider: "p", Model: "a"}, {Provider: "p", Model: "b", AllowFallback: true}}},
		{ID: "resolve", Name: "難件", Role: "worker"},
		{ID: "old", Name: "旧担当", Role: "lead", Disabled: true},
	}}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(good)
	if err != nil {
		t.Fatal(err)
	}
	var clone Config
	if err := json.Unmarshal(raw, &clone, json.RejectUnknownMembers(true)); err != nil || !reflect.DeepEqual(good, clone) {
		t.Fatalf("policy did not roundtrip %s %v", raw, err)
	}
	for k, mutate := range map[string]func([]Purpose){
		"negative total":      func(p []Purpose) { p[0].MaxActive = -1 },
		"negative parent cap": func(p []Purpose) { p[0].MaxPerParent = -1 },
		"parent not lead":     func(p []Purpose) { p[0].Parents[0] = "resolve" },
		"parent disabled":     func(p []Purpose) { p[0].Parents[0] = "old" },
		"parent missing":      func(p []Purpose) { p[0].Parents[0] = "unknown" },
		"duplicate parent":    func(p []Purpose) { p[0].Parents[0] = "main" },
		"lead under lead":     func(p []Purpose) { p[1].Parents[0] = "verify" },
		"main has parent":     func(p []Purpose) { p[2].Parents = []string{"verify"} },
		"main has total cap":  func(p []Purpose) { p[2].MaxActive = 1 },
		"main has parent cap": func(p []Purpose) { p[2].MaxPerParent = 1 },
	} {
		bad := good.Clone()
		mutate(bad.Purposes)
		if bad.Validate() == nil {
			t.Errorf("accepted %s", k)
		}
	}
	if !reflect.DeepEqual(good, clone) {
		t.Fatal("parent list leaked from draft")
	}
}
