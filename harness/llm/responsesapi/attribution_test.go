package responsesapi

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// codexUsage has the shape of a Codex usage object: the counters, their
// details, and the attribution of the counters to each input item (with the
// counters of each content part) and request field.
const codexUsage = `{"input_tokens":8013,"input_tokens_details":{"cached_tokens":7808,"cache_write_tokens":0,"cache_write_tokens_details":{"ttl_30m_tokens":0,"ttl_12h_tokens":0}},` +
	`"output_tokens":96,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":8109,"attribution":{"items":{` +
	`"msg_fixture1":{"input_tokens":5712,"cached_tokens":5712,"cache_write_tokens":0,"output_tokens":0,"content":[{"input_tokens":5000,"cached_tokens":5000,"cache_write_tokens":0,"output_tokens":0},{"input_tokens":712,"cached_tokens":712,"cache_write_tokens":0,"output_tokens":0}]},` +
	`"rs_fixture2":{"input_tokens":1150,"cached_tokens":1106,"cache_write_tokens":0,"output_tokens":0},` +
	`"fc_fixture3":{"input_tokens":159,"cached_tokens":0,"cache_write_tokens":0,"output_tokens":0,"content":[{"input_tokens":159,"cached_tokens":0,"cache_write_tokens":0,"output_tokens":0}]},` +
	`"fc_fixture4":{"input_tokens":2,"cached_tokens":0,"cache_write_tokens":0,"output_tokens":96}},` +
	`"request_fields":{"tools":{"input_tokens":990,"cached_tokens":990,"cache_write_tokens":0,"output_tokens":0}}}}`

const codexUsageTotals = `{"input_tokens":8013,"input_tokens_details":{"cached_tokens":7808,"cache_write_tokens":0,"cache_write_tokens_details":{"ttl_30m_tokens":0,"ttl_12h_tokens":0}},` +
	`"output_tokens":96,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":8109,"attribution_totals":{` +
	`"items":{"count":4,"sum":{"input_tokens":7023,"cached_tokens":6818,"cache_write_tokens":0,"output_tokens":96}},` +
	`"request_fields":{"count":1,"sum":{"input_tokens":990,"cached_tokens":990,"cache_write_tokens":0,"output_tokens":0}}}}`

// longCodexUsage builds an attribution like those of long Codex contexts:
// hundreds of items, most with content parts, whose counters add up to the
// usage's own.
func longCodexUsage(items int) string {
	var b strings.Builder
	var input, cached, output int64
	entry := func(in, ca, out int64) string {
		return fmt.Sprintf(`"input_tokens":%d,"cached_tokens":%d,"cache_write_tokens":0,"output_tokens":%d`, in, ca, out)
	}
	for i := range items {
		in := int64(40 + i*37%900)
		ca := in
		if i >= items-3 {
			ca = 0 // the newest items are not cached yet
		}
		var out int64
		if i == items-1 {
			out = 512
		}
		input, cached, output = input+in, cached+ca, output+out
		if i > 0 {
			b.WriteByte(',')
		}
		prefix := [...]string{"msg", "fc", "rs", "fco"}[i%4]
		fmt.Fprintf(&b, `"%s_%048x":{%s`, prefix, i, entry(in, ca, out))
		if i%4 != 2 {
			first := in / 3
			fmt.Fprintf(&b, `,"content":[{%s},{%s}]`, entry(first, min(first, ca), 0), entry(in-first, ca-min(first, ca), out))
		}
		b.WriteByte('}')
	}
	const tools = 4183
	return fmt.Sprintf(`{"input_tokens":%d,"input_tokens_details":{"cached_tokens":%d,"cache_write_tokens":0,"cache_write_tokens_details":{"ttl_30m_tokens":0,"ttl_12h_tokens":0}},`+
		`"output_tokens":%d,"output_tokens_details":{"reasoning_tokens":448},"total_tokens":%d,"attribution":{"items":{%s},"request_fields":{"tools":{%s}}}}`,
		input+tools, cached+tools, output, input+tools+output, b.String(), entry(tools, tools, 0))
}

func codexResponseBody(usage string) []byte {
	return []byte(`{"id":"response-1","status":"completed","output":[{"id":"msg_out","type":"message","role":"assistant","status":"completed",` +
		`"content":[{"type":"output_text","text":"done","annotations":[]}]}],"usage":` + usage + `}`)
}

func usageMembers(t *testing.T, raw jsontext.Value) map[string]jsontext.Value {
	t.Helper()
	var members map[string]jsontext.Value
	if err := json.Unmarshal(raw, &members); err != nil {
		t.Fatalf("decode usage %.300s: %v", raw, err)
	}
	return members
}

// The record of a response keeps the totals of the attribution instead of its
// entries. Every other member and every counter Unreal reads stays the same.
func TestResponseKeepsAttributionTotals(t *testing.T) {
	for _, tc := range []struct {
		name, usage, want string
		items             int64
	}{
		{name: "fixture", usage: codexUsage, want: codexUsageTotals, items: 4},
		{name: "long context", usage: longCodexUsage(437), items: 437},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, err := decodeResponse(codexResponseBody(tc.usage))
			if err != nil {
				t.Fatal(err)
			}
			markUnreportedCacheCounters(&response.Usage)
			raw := response.Usage.Raw
			if tc.want != "" && string(raw) != tc.want {
				t.Fatalf("raw usage = %s\nwant %s", raw, tc.want)
			}
			if bytes.Contains(raw, []byte(`"attribution":`)) || !bytes.Contains(raw, []byte(`"attribution_totals":`)) {
				t.Fatalf("raw usage kept the entries or lost the totals: %.300s", raw)
			}
			original, summarized := usageMembers(t, jsontext.Value(tc.usage)), usageMembers(t, raw)
			delete(original, "attribution")
			totals := summarized["attribution_totals"]
			delete(summarized, "attribution_totals")
			if !maps.EqualFunc(original, summarized, func(a, b jsontext.Value) bool { return bytes.Equal(a, b) }) {
				t.Fatalf("other usage members changed: %s, want %s", summarized, original)
			}

			// The totals of all groups equal the usage's own counters.
			var groups map[string]struct {
				Count int64            `json:"count"`
				Sum   map[string]int64 `json:"sum"`
			}
			if err := json.Unmarshal(totals, &groups, json.RejectUnknownMembers(true)); err != nil {
				t.Fatal(err)
			}
			var counters struct {
				Input   int64 `json:"input_tokens"`
				Output  int64 `json:"output_tokens"`
				Details struct {
					Cached int64 `json:"cached_tokens"`
					Write  int64 `json:"cache_write_tokens"`
				} `json:"input_tokens_details"`
			}
			if err := json.Unmarshal(jsontext.Value(tc.usage), &counters); err != nil {
				t.Fatal(err)
			}
			sums := map[string]int64{}
			for _, g := range groups {
				for name, value := range g.Sum {
					sums[name] += value
				}
			}
			want := map[string]int64{"input_tokens": counters.Input, "cached_tokens": counters.Details.Cached,
				"cache_write_tokens": counters.Details.Write, "output_tokens": counters.Output}
			if !maps.Equal(sums, want) || len(groups) != 2 || groups["items"].Count != tc.items || groups["request_fields"].Count != 1 {
				t.Fatalf("attribution totals %s add up to %v, want %v", totals, sums, want)
			}

			// The counters decoded from the response are those of the verbatim
			// usage that the record used to keep.
			old := response.Usage
			old.Raw, old.Unknown = jsontext.Value(tc.usage), nil
			markUnreportedCacheCounters(&old)
			if old.InputTokens != counters.Input || old.CachedInputTokens != counters.Details.Cached || old.OutputTokens != counters.Output ||
				!slices.Equal(old.Unknown, response.Usage.Unknown) || llm.ReportedTokens(old) != llm.ReportedTokens(response.Usage) {
				t.Fatalf("usage = %+v, want the counters of %+v", response.Usage, old)
			}
			t.Logf("raw usage %d bytes -> %d bytes", len(tc.usage), len(raw))
		})
	}
}

func TestSummarizeAttribution(t *testing.T) {
	kept := []string{
		``,
		`null`,
		`[]`,
		`{}`,
		`{"input_tokens":1,"output_tokens":2}`,
		`{"attribution":null}`,
		`{"attribution":[]}`,
		`{"attribution":{"items":[1,2]}}`,
		`{"attribution":{"items":{"test":9007199254740993}}}`,
		`{"attribution":{"items":{"a":{"input_tokens":1.5}}}}`,
		`{"attribution":{"items":{"a":{"input_tokens":1e3}}}}`,
		`{"attribution":{"items":{"a":{"input_tokens":"1"}}}}`,
		`{"attribution":{"items":{"a":{"input_tokens":null}}}}`,
		`{"attribution":{"items":{"a":{"input_tokens":99999999999999999999}}}}`,
		`{"attribution":{"items":{"a":{"input_tokens":9223372036854775807},"b":{"input_tokens":1}}}}`,
		`{"attribution":{"items":{"a":{"input_tokens":-9223372036854775808},"b":{"input_tokens":-1}}}}`,
		`{"attribution":{},"attribution_totals":{}}`,
		`{"attribution_totals":{},"attribution":{}}`,
		`{"attribution":{}`,
		`{"attribution":{}} {}`,
	}
	for _, raw := range kept {
		got := summarizeAttribution(jsontext.Value(raw))
		if string(got) != raw {
			t.Errorf("summarizeAttribution(%s) = %s, want it unchanged", raw, got)
		}
	}
	// The escape is built here so that it reaches the parser as written.
	escaped := `"a` + "\\" + `u00e9"`
	for _, tc := range []struct{ raw, want string }{
		{`{"attribution":{}}`, `{"attribution_totals":{}}`},
		{`{"attribution":{"items":{}}}`, `{"attribution_totals":{"items":{"count":0,"sum":{}}}}`},
		{`{"attribution":{"items":{"a":{},"b":{"content":[{"input_tokens":3}],"meta":{"x":1}}}}}`, `{"attribution_totals":{"items":{"count":2,"sum":{}}}}`},
		{`{"attribution":{"items":{"a":{"output_tokens":2,"input_tokens":-1},"b":{"input_tokens":5,"new_tokens":7}}}}`,
			`{"attribution_totals":{"items":{"count":2,"sum":{"output_tokens":2,"input_tokens":4,"new_tokens":7}}}}`},
		// The other members are copied byte for byte and in their order.
		{`{"z":[1, 2],"attribution":{"items":{"a":{"input_tokens":9223372036854775807}}},"opencode":{"billing_source":"go","list_cost":1e-3},` + escaped + `:` + escaped + `}`,
			`{"z":[1, 2],"attribution_totals":{"items":{"count":1,"sum":{"input_tokens":9223372036854775807}}},"opencode":{"billing_source":"go","list_cost":1e-3},` + escaped + `:` + escaped + `}`},
		{` { "a" : 1 , "attribution" : { "request_fields" : { "tools" : { "input_tokens" : 3 } } } } `,
			`{"a":1,"attribution_totals":{"request_fields":{"count":1,"sum":{"input_tokens":3}}}}`},
	} {
		got := summarizeAttribution(jsontext.Value(tc.raw))
		if string(got) != tc.want {
			t.Errorf("summarizeAttribution(%s) = %s, want %s", tc.raw, got, tc.want)
		}
		if !got.IsValid() {
			t.Errorf("summarizeAttribution(%s) is not valid JSON", tc.raw)
		}
	}
}
