package analysis

import (
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// TreeData is the analysis result passed to the attached terminal. The terminal
// adds its live evidence and still exports the public Report, not this value.
type TreeData struct {
	Report       Report
	Subscription llm.SubscriptionObservations
	screen       bool
}

type reportData Report

type treeDataJSON struct {
	Work          *WorkLinks           `json:",omitzero"`
	Orchestration *OrchestrationReport `json:",omitzero"`
	Report        reportData
	Subscription  llm.SubscriptionObservations `json:",omitzero"`
	Dashboard     *Dashboard                   `json:",omitzero"`
	Questions     map[int]string               `json:",omitzero"`
	OpenLimit     time.Time                    `json:",omitzero"`
	OpenApprovals map[string]time.Time         `json:",omitzero"`
}

func (d TreeData) MarshalJSON() ([]byte, error) {
	wire := treeDataJSON{Report: reportData(d.Report), Subscription: d.Subscription, Dashboard: d.Report.Dashboard}
	if tree := d.Report.Tree; tree != nil {
		wire.Work, wire.Orchestration = tree.Work, tree.Orchestration
	}
	if dash := wire.Dashboard; dash != nil {
		wire.OpenLimit, wire.OpenApprovals = dash.Wall.openLimit, dash.Wall.openApprovals
	}
	for i, event := range d.Report.Timeline {
		if event.Question != "" {
			if wire.Questions == nil {
				wire.Questions = make(map[int]string)
			}
			wire.Questions[i] = event.Question
		}
	}
	return json.Marshal(wire, jsonv1.FormatDurationAsNano(true), json.OmitZeroStructFields(d.screen))
}

func (d *TreeData) UnmarshalJSON(raw []byte) error {
	var wire treeDataJSON
	if err := json.Unmarshal(raw, &wire, jsonv1.FormatDurationAsNano(true)); err != nil {
		return err
	}
	if dash := wire.Dashboard; dash != nil {
		dash.Wall.openLimit, dash.Wall.openApprovals = wire.OpenLimit, wire.OpenApprovals
	}
	for i, question := range wire.Questions {
		if i >= 0 && i < len(wire.Report.Timeline) {
			wire.Report.Timeline[i].Question = question
		}
	}
	*d = TreeData{Report: Report(wire.Report), Subscription: wire.Subscription}
	d.Report.Dashboard = wire.Dashboard
	if tree := d.Report.Tree; tree != nil {
		tree.Work, tree.Orchestration = wire.Work, wire.Orchestration
	}
	return nil
}
