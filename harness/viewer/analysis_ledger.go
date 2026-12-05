package viewer

import (
	"context"
	"slices"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/usage"
)

// The ordinary usage RPC and CLI still receive the whole ledger. Analysis
// requests only the charge lines or the child call/budget columns it displays.
type analysisLedger struct {
	Root      session.ID
	Providers []analysisChargeGroup `json:",omitzero"`
	ModelRole []analysisChargeGroup `json:",omitzero"`
	Spend     []usage.Spend         `json:",omitzero"`
	Children  []analysisChildBudget `json:",omitzero"`
}

type analysisChargeGroup struct {
	Provider, Model, Role string           `json:",omitzero"`
	Charges               []analysisCharge `json:",omitzero"`
	ChargeUnknown         int              `json:",omitzero"`
}

type analysisCharge struct {
	Currency, BillingSource string `json:",omitzero"`
	Calls                   int    `json:",omitzero"`
	Charged                 usage.Counter[float64]
}

type analysisChildBudget struct {
	ID                 session.ID
	State              string `json:",omitzero"`
	BudgetSteps, Calls int    `json:",omitzero"`
	Partial            bool   `json:",omitzero"`
}

func projectAnalysisLedger(r subagent.UsageReport, view string) *analysisLedger {
	out := &analysisLedger{Root: r.Root}
	if view == "Agents" {
		for _, row := range r.Sessions {
			if row.ID == r.Root {
				continue
			}
			child := analysisChildBudget{ID: row.ID, BudgetSteps: row.BudgetSteps, Calls: row.Subtree.Calls, Partial: row.Partial}
			if row.State == "queued" {
				child.State = row.State
			}
			out.Children = append(out.Children, child)
		}
		return out
	}
	group := func(g usage.Group, provider bool) analysisChargeGroup {
		row := analysisChargeGroup{Provider: g.Provider, Model: g.Model, Role: g.Role, ChargeUnknown: g.ChargeUnknown}
		for _, a := range g.Charges {
			if provider {
				if a.BillingSource == "" && a.Charged.Value != nil {
					row.Charges = append(row.Charges, analysisCharge{Currency: a.Currency, Charged: usage.Counter[float64]{Value: a.Charged.Value}})
				}
			} else {
				row.Charges = append(row.Charges, analysisCharge{Currency: a.Currency, BillingSource: a.BillingSource, Calls: a.Calls, Charged: a.Charged})
			}
		}
		return row
	}
	hasProvider := func(provider string) bool {
		return slices.ContainsFunc(r.All.ByProvider, func(g usage.Group) bool { return g.Provider == provider })
	}
	for _, g := range r.All.ByProvider {
		out.Providers = append(out.Providers, group(g, true))
	}
	for _, g := range r.All.ByModelRole {
		if hasProvider(g.Provider) {
			out.ModelRole = append(out.ModelRole, group(g, false))
		}
	}
	for _, s := range r.Spend {
		if s.Hourly != nil && hasProvider(s.Provider) && !slices.ContainsFunc(r.Allowances, func(a usage.Allowance) bool { return a.Provider == s.Provider }) {
			out.Spend = append(out.Spend, usage.Spend{Provider: s.Provider, Currency: s.Currency, Hourly: s.Hourly, RatePartial: s.RatePartial})
		}
	}
	return out
}

// AnalysisUsage returns a view's ledger fields in the existing renderer's
// input types, without transferring the rest of the usage report.
func (r Remote) AnalysisUsage(ctx context.Context, since time.Duration, view AnalysisView) (subagent.UsageReport, error) {
	reply, err := r.exchange(ctx, extensionRequest{Action: "usage", ParentID: r.ParentID, Since: since.String(), AnalysisView: view})
	if err != nil {
		return subagent.UsageReport{}, err
	}
	ledger := reply.AnalysisLedger
	if ledger == nil || ledger.Root != r.ParentID {
		return subagent.UsageReport{}, ErrInvalidPage
	}
	out := subagent.UsageReport{Root: ledger.Root, Spend: ledger.Spend}
	groups := func(rows []analysisChargeGroup) []usage.Group {
		var result []usage.Group
		for _, row := range rows {
			g := usage.Group{Provider: row.Provider, Model: row.Model, Role: row.Role, Totals: usage.Totals{ChargeUnknown: row.ChargeUnknown}}
			for _, a := range row.Charges {
				g.Charges = append(g.Charges, usage.Amounts{Currency: a.Currency, BillingSource: a.BillingSource, Calls: a.Calls, Charged: a.Charged})
			}
			result = append(result, g)
		}
		return result
	}
	out.All.ByProvider, out.All.ByModelRole = groups(ledger.Providers), groups(ledger.ModelRole)
	for _, row := range ledger.Children {
		out.Sessions = append(out.Sessions, subagent.SessionUsage{ID: row.ID, State: row.State, BudgetSteps: row.BudgetSteps,
			Partial: row.Partial, Subtree: usage.Totals{Calls: row.Calls}})
	}
	return out, nil
}
