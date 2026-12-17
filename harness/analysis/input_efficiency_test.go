package analysis

import (
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"testing"
)

func TestNonReadInputDoesNotDoubleCountWritesOrDropUnknown(t *testing.T) {
	g := contextGroups{}
	c := g.group(ContextDimensions{})
	r := &contextRequest{countKnown: true}
	measureCache(c, "first", r, llm.RequestUsage{Input: new(int64(200)), Read: new(int64(50)), Write: new(int64(70)), Output: new(int64(6))})
	measureCache(c, "within", r, llm.RequestUsage{Input: new(int64(300)), Read: new(int64(250))})
	measureCache(c, "within", r, llm.RequestUsage{Input: new(int64(200))})
	measureCache(c, "within", r, llm.RequestUsage{Input: new(int64(2)), Read: new(int64(20))})
	report := g.report(false)[0].Numbers
	for k, want := range map[string]float64{"first_nonread": 150, "within_nonread": 50, "nonread": 200, "nonread_per_request": 100, "first_hit_percent": 25, "first_uncached": 80, "first_output": 6} {
		if v := report[k]; v.Value == nil || *v.Value != want {
			t.Errorf("%s got %+v want %v", k, v, want)
		}
	}
	if report["nonread_per_request"].Missing != 2 {
		t.Fatal(report["nonread_per_request"])
	}
}
