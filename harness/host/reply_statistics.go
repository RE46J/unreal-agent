package host

import (
	"slices"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// ReplyMeter is the bounded projection shared by live history and tail attach.
// Intermediate tool rounds contribute to the measurement, but publishing every
// round (or every progress event) makes a long reply visibly flicker. The raw
// per-call counters in the Session and the analysis ledger stay unchanged.
type ReplyMeter struct {
	Input, Read int64
	Pending     ReplySample
	Compaction  session.TurnID
}

type ReplySample struct {
	Generation      llm.GenerationStatistics
	Input, Read     int64
	IncompleteCache bool
}

// Observe returns a sample only when a sequence of tool calls reaches a final
// model response. No operation/approval wait time enters its generation rate.
func (m *ReplyMeter) Observe(data any) (llm.GenerationStatistics, bool) {
	switch d := data.(type) {
	case session.Turn:
		if d.Type == session.TurnCompaction {
			m.Compaction = d.ID
		}
	case inbox.Input:
		if d.Kind != inbox.InputControl {
			break
		}
		if c, err := d.DecodeControlMessage(); err == nil && (c.Mode == inbox.InterruptAgent || c.Mode == inbox.StopHard) {
			m.Pending = ReplySample{}
		}
	case sessionstore.ModelResponse:
		if m.Compaction != "" && m.Compaction == d.TurnID {
			m.Compaction = ""
			break
		}
		r := d.Response
		if r.Failure != nil || d.AdapterError || r.Stop == llm.StopWindowBoundary {
			break
		}
		g := llm.GenerationStatistics{Model: r.Model, Tokens: llm.ReportedTokens(r.Usage)}
		if r.Generation != nil && r.Generation.Valid() {
			g = *r.Generation
			if g.Model == "" {
				g.Model = r.Model
			}
			if !g.Tokens.InputKnown || !g.Tokens.OutputKnown {
				t := llm.ReportedTokens(r.Usage)
				if !g.Tokens.InputKnown && !g.ContextKnown {
					g.Tokens.Input, g.Tokens.InputKnown = t.Input, t.InputKnown
				}
				if !g.Tokens.OutputKnown {
					g.Tokens.Output, g.Tokens.OutputKnown = t.Output, t.OutputKnown
				}
			}
		}
		p := &m.Pending
		if g.Model != "" && p.Generation.Model != "" && g.Model != p.Generation.Model {
			*p = ReplySample{}
		}
		u := r.Usage
		if u.InputTokens <= 0 || u.CachedInputTokens < 0 || u.CachedInputTokens > u.InputTokens || slices.Contains(u.Unknown, llm.UsageInput) || slices.Contains(u.Unknown, llm.UsageCachedInput) {
			p.IncompleteCache = true
		} else {
			p.Input += u.InputTokens
			p.Read += u.CachedInputTokens
		}
		// The context gauge represents the final request, never the sum of
		// all inputs. For speed, divide measured output by measured duration.
		if _, ok := p.Generation.OutputTPS(); ok {
			if _, measured := g.OutputTPS(); !measured {
				g.DurationMicros, g.Source = p.Generation.DurationMicros, p.Generation.Source
				g.Tokens.Output, g.Tokens.OutputKnown = p.Generation.Tokens.Output, true
			} else {
				g.DurationMicros += p.Generation.DurationMicros
				g.Tokens.Output += p.Generation.Tokens.Output
				if p.Generation.Source == "client_clock" {
					g.Source = "client_clock"
				}
			}
		}
		p.Generation = g
		for _, item := range r.Output {
			if call, ok := item.Data.(llm.ToolCall); item.Type == llm.ItemToolCall && (!ok || !call.Incomplete) {
				return llm.GenerationStatistics{}, false
			}
		}
		m.Input, m.Read = p.Input, p.Read
		if p.IncompleteCache {
			m.Input, m.Read = 0, 0
		}
		*p = ReplySample{}
		return g, true
	}
	return llm.GenerationStatistics{}, false
}

// DifferentRuntime reports changes that invalidate the displayed measurements.
// An effort change alone keeps the same context limit and model.
func DifferentRuntime(from, to *sessionstore.RuntimeSelection) bool {
	return from != nil && to != nil && (from.Provider != to.Provider || from.Model != to.Model)
}
