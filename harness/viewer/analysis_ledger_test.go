package viewer

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"reflect"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/usage"
)

func TestAnalysisLedgerProjection(t *testing.T) {
	charged := usage.Counter[float64]{Value: new(0.27), Unknown: 2}
	charge := usage.Amounts{Currency: "USD", Calls: 5, Charged: charged, List: usage.Counter[float64]{Value: new(1.2)}}
	base := usage.Totals{Calls: 5, Input: usage.Counter[int64]{Value: new(int64(80))}, Charges: []usage.Amounts{charge}, ChargeUnknown: 2}
	r := subagent.UsageReport{Root: "main", All: usage.Window{
		ByProvider:  []usage.Group{{Provider: "p1", Totals: base}, {Provider: "p2", Totals: base}},
		ByModelRole: []usage.Group{{Provider: "p1", Model: "model", Role: "worker", Totals: base}},
	}, Sessions: []subagent.SessionUsage{
		{ID: "main", Subtree: base}, {ID: "child", Title: "not on wire", State: "queued", Partial: true, BudgetSteps: 2, Subtree: base},
	}, Spend: []usage.Spend{
		{Provider: "p1", Currency: "USD", Hourly: new(1.5), Today: new(5.0)},
		{Provider: "p2", Currency: "USD", Hourly: new(2.5), Today: new(5.0)},
	}, Allowances: []usage.Allowance{{SubscriptionObservation: llm.SubscriptionObservation{Provider: "p2"}}}}
	for _, name := range []string{"Usage", "Agents"} {
		t.Run(name, func(t *testing.T) {
			remote := Remote{ParentID: "main", Call: func(_ context.Context, raw jsontext.Value) (jsontext.Value, error) {
				var q extensionRequest
				must(t, json.Unmarshal(raw, &q))
				if q.Action != "usage" || q.View != name || q.Since != time.Hour.String() || q.ParentID != r.Root {
					t.Fatalf("ledger request = %s", raw)
				}
				reply, err := json.Marshal(extensionReply{AnalysisLedger: projectAnalysisLedger(r, q.View)})
				must(t, err)
				for _, key := range []string{`"Input"`, `"List"`, `"Sessions"`, `"Allowances"`, `"Today"`, `"Subtree"`, `"Last60m"`} {
					if bytes.Contains(reply, []byte(key)) {
						t.Fatalf("unused field %s in %s", key, reply)
					}
				}
				return reply, nil
			}}
			got, err := remote.AnalysisUsage(t.Context(), time.Hour, AnalysisView{View: name})
			must(t, err)
			if name == "Usage" {
				if len(got.Sessions) != 0 || len(got.Spend) != 1 || got.Spend[0].Provider != "p1" || len(got.All.ByProvider) != 2 || len(got.All.ByModelRole) != 1 ||
					got.All.ByProvider[0].DollarText() != base.DollarText() || !reflect.DeepEqual(got.All.ByModelRole[0].Charges[0].PerCall(), charge.PerCall()) {
					t.Fatalf("lost charge evidence: %+v", got)
				}
			} else if len(got.All.ByProvider) != 0 || len(got.Spend) != 0 || len(got.Sessions) != 1 || got.Sessions[0].ID != "child" ||
				got.Sessions[0].State != "queued" || got.Sessions[0].Subtree.Calls != base.Calls || !got.Sessions[0].Partial || got.Sessions[0].BudgetSteps != 2 {
				t.Fatalf("lost call/budget evidence: %+v", got)
			}
		})
	}
}
