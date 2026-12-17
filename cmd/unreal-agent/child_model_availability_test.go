package main

import (
	"errors"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"strings"
	"testing"
)

func TestRetiredWorkerDoesNotBlockBuiltinLeadOrChangeWorkerChoice(t *testing.T) {
	const missing = "removed-worker-model"
	f := newVersionRewriteFixture(t, subagentModelChoice{Provider: astraProv, Model: missing})
	f.c.BuiltinSubagents = true
	tmpl := f.leadTemplate(t)
	tmpl.Subagents["worker-high"] = tmpl.Subagents["worker-low"]
	chosen, notes, err := f.resolve(t, "lead", tmpl, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s := selectionOf(t, chosen); s.Model != newAstra || s.Provider != astraProv {
		t.Fatal("wrong lead selection", s)
	}
	if err := childTemplateValidator(f.c)(tmpl, chosen); err != nil {
		t.Fatal("recorded lead would not start", err)
	}
	if len(notes) != 1 || notes[0].Kind != llm.ActivityChildModelUnavailable || !strings.Contains(notes[0].Text, "lead 配下の worker") || !strings.Contains(notes[0].Text, astraProv+"/"+missing) {
		t.Fatalf("expected one targeted warning: %+v", notes)
	}
	if got := f.activityRecords(t, llm.ActivityChildModelUnavailable); len(got) != 1 || got[0].Reason != notes[0].Text {
		t.Fatal("warning not shown to the owning session", got)
	}
	// The same lookup a built-in lead performs at the actual worker start.
	cfg := f.c
	configureWorkerModels(&cfg, f.modelFile, nil, subagent.ChildConfig{ParentID: f.parent.ID, Template: "lead"})
	_, err = cfg.ResolveChildRuntime(t.Context(), f.parent, "worker-low", chosen.Subagents["worker-low"], nil)
	var re *subagent.RuntimeError
	if !errors.As(err, &re) || re.Code != "invalid_model" || !strings.Contains(re.Hint, missing) || !strings.Contains(re.Hint, astraProv) || !strings.Contains(re.Hint, "worker-low") {
		t.Fatalf("missing role silently rerouted or misdiagnosed: %v", err)
	}
	scope := f.scope()
	saved, err := scope.read(t.Context(), f.parent.ID)
	if err != nil || saved.choice("worker").Model != missing {
		t.Fatal("role changed", saved, err)
	}
	// User correction takes effect on the next request; do not recreate the lead.
	_, err = scope.update(f.parent.ID, false, func(m *subagentModel) bool {
		m.setRole("worker", subagentModelChoice{Provider: astraProv, Model: newAstra})
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := cfg.ResolveChildRuntime(t.Context(), f.parent, "worker-low", chosen.Subagents["worker-low"], nil)
	if err != nil || selectionOf(t, worker).Model != newAstra {
		t.Fatal("corrected role still blocked", err)
	}
}
func TestMissingWorkerAndExplicitLeadAreDistinct(t *testing.T) {
	f := newVersionRewriteFixture(t, subagentModelChoice{Provider: astraProv, Model: "gone-worker"})
	_, _, err := f.resolve(t, "lead", f.leadTemplate(t), nil)
	var re *subagent.RuntimeError
	if !errors.As(err, &re) || re.Code != "invalid_model" || !strings.Contains(re.Hint, "lead 配下の worker") || !strings.Contains(re.Hint, astraProv+"/gone-worker") {
		t.Fatal("operator template lost cause", err)
	}
	f.c.BuiltinSubagents = true
	_, notes, err := f.resolve(t, "lead", f.leadTemplate(t), &subagent.RuntimeRequest{Provider: astraProv, Model: "gone-lead"})
	if !errors.As(err, &re) || re.Code != "invalid_model" || !strings.Contains(re.Hint, "gone-lead") || strings.Contains(re.Hint, "worker") || len(notes) != 0 {
		t.Fatal("explicit missing lead misdiagnosed", err, notes)
	}
}

func TestChildStartProblemPresentsActionAndProtectsInternalDetail(t *testing.T) {
	q := modelRequest{Template: "lead", ChildRuntime: &subagent.RuntimeRequest{Provider: astraProv, Model: "gone"}}
	for _, tc := range []struct{ code, hint, want string }{
		{"invalid_model", "model gone is not in catalog", astraProv + "/gone"},
		{"invalid_model", "lead 配下の worker の fake/removed が使えません。", "fake/removed"},
		{"provider_unavailable", "ログインが必要です。/login", "/login"},
		{"permission_denied", "stage=internal", "/permissions"},
		{"provider_unavailable", "token=abc", "非表示"},
		{"unknown_code", "socket=/private/test", "設定"},
	} {
		text := childStartProblem(q, modelReply{Error: tc.code, Hint: tc.hint})
		if !strings.Contains(text, tc.want) || strings.Contains(text, tc.code) || strings.Contains(text, "token=") || strings.Contains(text, "stage=") || strings.Contains(text, "/private/") || strings.Contains(text, "input ID") {
			t.Fatal(text)
		}
	}
}
