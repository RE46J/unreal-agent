package contextstate

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"github.com/unreallabsai/unreal-agent/harness/record"
)

// Project runs on the rendered snapshot, never on mutable replay state. A
// native tool can link to the exact receipt; the CLI links to current L3.
func (v StateSelection) Project(full []byte, operation string, options ...json.Options) ([]byte, error) {
	if !v.Summary && v.Section == "" {
		return full, nil
	}
	var s State
	if err := json.Unmarshal(full, &s); err != nil {
		return nil, err
	}
	loc := record.Address{Session: s.Session.ID, Kind: record.ContextIndex, Section: "state"}.Locator()
	if operation != "" {
		loc = record.Output(s.Session.ID, operation, record.State)
	}
	if v.Section != "" {
		var fields map[string]jsontext.Value
		if err := json.Unmarshal(full, &fields); err != nil {
			return nil, err
		}
		value, ok := fields[v.Section]
		if !ok {
			return nil, fmt.Errorf("unknown state section %q", v.Section)
		}
		return json.Marshal(struct {
			Locator record.Locator `json:"locator"`
			Section string         `json:"section"`
			Value   jsontext.Value `json:"value"`
		}{loc, v.Section, value}, options...)
	}
	type step struct {
		ID      string     `json:"id"`
		Status  PlanStatus `json:"status"`
		Text    string     `json:"text"`
		Sources int        `json:"sources"`
	}
	var steps []step
	for _, p := range s.Plan.Steps {
		steps = append(steps, step{p.ID, p.Status, p.Text, len(p.Sources)})
	}
	counts := map[string]int{
		"requests": len(s.Requests.Current), "rules": len(s.Rules), "decisions": len(s.Decisions),
		"children": len(s.Children.Current), "approvals": len(s.Approvals.Current), "waiting": len(s.Waiting.Current),
		"questions_to_user": len(s.QuestionsToUser.Current), "artifacts": len(s.Artifacts.Current), "issues": len(s.Issues.Current),
		"done_while_idle": len(s.DoneWhileIdle.Current), "recent_events": len(s.RecentEvents),
	}
	options = append(options, json.Deterministic(true))
	return json.Marshal(struct {
		Locator record.Locator `json:"locator"`
		Session string         `json:"session"`
		Current map[string]int `json:"current"`
		Plan    []step         `json:"plan"`
	}{loc, s.Session.ID, counts, steps}, options...)
}
