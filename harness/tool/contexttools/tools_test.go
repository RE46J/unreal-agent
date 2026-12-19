package contexttools

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
)

type recordingContext struct{ spec operation.Spec }

func (c *recordingContext) Submit(s operation.Spec) operation.ID { c.spec = s; return "op" }

func TestGuidanceUsesCanonicalEvidence(t *testing.T) {
	const opening = "Use StateShow for current Session state and RecordShow or RecordFind for canonical evidence."
	if !strings.HasPrefix(Guidance, opening) {
		t.Errorf("Guidance does not start with %q: %q", opening, Guidance)
	}
	if strings.Contains(Guidance, "already in this window first") {
		t.Error("Guidance still prioritizes evidence already in the window")
	}
	for _, sentence := range []string{
		"Recheck changed facts.",
		"Distinguish a child report from a user instruction to stop.",
		"Keep the source and release condition of a wait.",
	} {
		if !strings.Contains(Guidance, sentence) {
			t.Errorf("Guidance is missing %q", sentence)
		}
	}
}

func TestStateShowViewLeavesFullReceipt(t *testing.T) {
	state := contextstate.State{Session: contextstate.Session{ID: "s"}, Rules: map[string]contextstate.Rule{"r": {Excerpt: strings.Repeat("本文", 3000)}}, Plan: contextstate.Plan{Steps: []contextstate.PlanStep{{ID: "step", Text: "verify", Status: contextstate.PlanDoing}}}}
	full, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	tr := translator{contextstate.Show}
	for _, tc := range []struct {
		args, contains string
		limit          int
	}{
		{`{}`, string(full), operation.DefaultMaxOutputLength},
		{`{"summary":true}`, `"rules":1`, operation.DefaultMaxOutputLength},
		{`{"section":"plan","max_output_length":1234}`, `"section":"plan"`, 1234},
	} {
		c := new(recordingContext)
		status := tr.Translate(c, llm.ToolCall{Arguments: tc.args})
		if status.Error != "" || c.spec.MaxOutputLength != tc.limit {
			t.Fatal(status, c.spec)
		}
		op := operation.Operation{ID: "op", Type: c.spec.Type, Version: c.spec.Version, State: c.spec.State, MaxOutputLength: c.spec.MaxOutputLength}
		job, err := operation.DecodeRemoteJobState(op)
		if err != nil {
			t.Fatal(err)
		}
		job.Handle = full
		step, err := operation.UpdateRemoteJob(op, job, operation.StatusCompleted)
		if err != nil {
			t.Fatal(err)
		}
		result, err := tr.TranslateResult("id", status, []operation.Operation{*step.Operation})
		if err != nil {
			t.Fatal(err)
		}
		value := result.Output[0].Value
		if !strings.Contains(value, tc.contains) || !strings.Contains(value, "verify") {
			t.Fatalf("wrong view (%d bytes)", len(value))
		}
		if tc.args != "{}" && (!strings.Contains(value, "rec:s/output/op/state") || strings.Contains(value, "本文")) {
			t.Fatal("missing locator or full body in short view")
		}
		saved, err := operation.DecodeRemoteJobState(*step.Operation)
		if err != nil || string(saved.Handle) != string(full) {
			t.Fatal("canonical evidence changed", err)
		}
	}
	if status := tr.Translate(new(recordingContext), llm.ToolCall{Arguments: `{"max_output_length":0}`}); status.Error == "" {
		t.Fatal("did not use existing output length validation")
	}
}
