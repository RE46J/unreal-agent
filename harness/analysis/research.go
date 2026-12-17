package analysis

import (
	"bytes"
	"encoding/csv"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
)

// External comparisons use a closed schema. Never pass through the Report:
// activity IDs, session names, project task labels and error strings may all
// contain identifying information. Model IDs on private routes are opaque.
type comparison struct {
	Schema   int
	Analyzer string
	At       time.Time
	Partial  bool
	*OrchestrationReport
	Work *WorkLinks
}

var publicModelID = regexp.MustCompile(`(?i)^(?:gpt-|o[134](?:-|$)|claude-|sonnet-|opus-|haiku-|deepseek-|muse-|gemini-|grok-|qwen-|kimi-|glm-|minimax-)[A-Za-z0-9._-]{0,110}$`)

func publicModel(k ModelKey) ModelKey {
	public := true
	switch k.Provider {
	case "openai-codex", "claude-code", "claude", "github-copilot", "opencode-go", "openai":
	default:
		public = false
		k.Provider = reportID("provider", k.Provider)
	}
	if !public || !publicModelID.MatchString(k.Model) {
		k.Model = reportID("model", k.Model)
	}
	switch k.Effort {
	case "", "none", "minimal", "low", "medium", "high", "xhigh", "max":
	default:
		k.Effort = reportID("effort", k.Effort)
	}
	return k
}

func safeUsage(u viewer.Usage) viewer.Usage {
	// Unknown field names are provider-supplied, preserve only the known set.
	fields := u.Unknown
	u.Unknown = nil
	for _, f := range fields {
		switch f {
		case llm.UsageInput, llm.UsageCachedInput, llm.UsageCacheWriteInput, llm.UsageOutput, llm.UsageReasoning:
			u.Unknown = append(u.Unknown, f)
		default:
			u.Partial = true
		}
	}
	return u
}

func researchReport(r Report) (comparison, error) {
	t := r.orchestrationTree()
	if t == nil || t.Orchestration == nil {
		return comparison{}, errors.New("no orchestration history available for comparison")
	}
	version, _, _ := strings.Cut(buildfeatures.Version(""), "\n")
	data := *t.Orchestration
	data.Total, data.Delegated = safeUsage(data.Total), safeUsage(data.Delegated)
	data.Actors = slices.Clone(data.Actors)
	for i := range data.Actors {
		a := &data.Actors[i]
		switch a.Layer {
		case "main", "lead", "worker", "collector":
		default:
			a.Layer = "unknown"
		}
		a.Usage, a.Inherited, a.Unassigned = safeUsage(a.Usage), safeUsage(a.Inherited), safeUsage(a.Unassigned)
		a.Periods = slices.Clone(a.Periods)
		for j := range a.Periods {
			p := &a.Periods[j]
			p.ModelKey, p.Usage = publicModel(p.ModelKey), safeUsage(p.Usage)
		}
		a.Records = slices.Clone(a.Records)
		for j := range a.Records {
			x := &a.Records[j]
			x.ModelKey, x.Usage = publicModel(x.ModelKey), safeUsage(x.Usage)
		}
	}
	return comparison{Schema: 1, Analyzer: version, At: r.At.UTC(), Partial: r.Partial || t.Partial || data.MissingActors != 0, OrchestrationReport: &data, Work: t.Work}, nil
}

func encodeComparison(r Report, asCSV bool) ([]byte, error) {
	c, err := researchReport(r)
	if err != nil {
		return nil, err
	}
	if !asCSV {
		return json.Marshal(c, jsontext.WithIndent("  "), json.Deterministic(true))
	}
	// Only execution rows have token columns. Totals and historical rows stay
	// in JSON metadata so a column sum never counts the same usage twice.
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	header := []string{"record", "session", "interval", "sequence", "turn_sequence", "at", "provider", "model", "effort", "fast", "source", "input", "cache_read", "cache_write", "output", "reasoning", "metadata_json"}
	if err = w.Write(header); err != nil {
		return nil, err
	}
	number := func(x int64, u viewer.Usage, f llm.UsageField) string {
		if !u.Known || slices.Contains(u.Unknown, f) {
			return ""
		}
		return strconv.FormatInt(x, 10)
	}
	emit := func(kind, id, period string, value any) {
		if err != nil {
			return
		}
		var raw []byte
		raw, err = json.Marshal(value, json.Deterministic(true))
		if err != nil {
			return
		}
		row := make([]string, len(header))
		row[0], row[1], row[2], row[len(row)-1] = kind, id, period, string(raw)
		if x, ok := value.(Execution); ok {
			if x.Sequence != 0 {
				row[3] = strconv.FormatUint(uint64(x.Sequence), 10)
			}
			if x.Turn != 0 {
				row[4] = strconv.FormatUint(uint64(x.Turn), 10)
			}
			if !x.At.IsZero() {
				row[5] = x.At.UTC().Format(time.RFC3339Nano)
			}
			row[6], row[7], row[8], row[9], row[10] = x.Provider, x.Model, x.Effort, x.Fast, x.Source
			if !x.Inherited {
				u := x.Usage
				row[11], row[12], row[13] = number(u.Input, u, llm.UsageInput), number(u.CachedInput, u, llm.UsageCachedInput), number(u.CacheWriteInput, u, llm.UsageCacheWriteInput)
				row[14], row[15] = number(u.Output, u, llm.UsageOutput), number(u.Reasoning, u, llm.UsageReasoning)
			}
		}
		err = w.Write(row)
	}
	actors, work := c.Actors, c.Work
	c.Actors, c.Work = nil, nil
	emit("report", "", "", c)
	for _, a := range actors {
		intervals, records := a.Periods, a.Records
		a.Periods, a.Records = nil, nil
		emit("actor", a.ID, "", a)
		for _, p := range intervals {
			emit("interval", a.ID, p.ID, p)
		}
		for _, x := range records {
			kind := "execution"
			if x.Inherited {
				kind = "inherited"
			}
			emit(kind, a.ID, x.Period, x)
		}
	}
	work.rows(emit)
	w.Flush()
	if err != nil {
		return nil, err
	}
	return b.Bytes(), w.Error()
}
