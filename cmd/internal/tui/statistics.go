package tui

import (
	"fmt"
	"math"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// Show only a completed reply. Progress can contain many tentative estimates
// per second; switching to it would also blank the last sample between tools.
func statisticsBar(s Snapshot, u UIState, l layout) line {
	unknown := u.Theme.symbol("—", "-")
	contextNumber, rate, cache := unknown, unknown, unknown
	var contextBar, speedBars, cacheBar line
	compact := func(n int64) string {
		return strings.ReplaceAll(strings.ReplaceAll(number(n), ".0k", "k"), ".0m", "m")
	}
	if stats := currentStatistics(s); stats != nil {
		if input, known := stats.ContextInput(); known {
			contextNumber = compact(input)
			if s.Selection != nil && s.Selection.ContextWindow > 0 {
				ratio := float64(input) / float64(s.Selection.ContextWindow)
				role := stateMain
				if ratio >= .9 {
					role = stateBad
				} else if ratio >= .7 {
					role = stateStall
				}
				contextBar = gaugeBar(ratio, 12, role, u.Theme)
			}
		}
		if value, known := stats.OutputTPS(); known {
			prefix := ""
			if stats.Source != "provider_api" {
				prefix = "~"
			}
			rate = fmt.Sprintf("%s%.1f tok/s", prefix, value)
		}
		speedBars = generationBars(s, u.Theme)
		if s.Replies.Input > 0 {
			ratio := float64(s.Replies.Read) / float64(s.Replies.Input)
			cache = fmt.Sprintf("%.2f%%", 100*ratio)
			cacheBar = gaugeBar(ratio, 10, stateDone, u.Theme)
		}
	}
	if s.Selection != nil && s.Selection.ContextWindow > 0 {
		contextNumber += "/" + compact(s.Selection.ContextWindow)
	}
	sep := u.Theme.symbol(" · ", " / ")
	cacheLabel, speedLabel, contextLabel := "キャッシュヒット ", "速度 ", "コンテキスト "
	build := func() line {
		return joined(textLine(cacheLabel, meta), cacheBar, textLine(cache+sep+speedLabel, meta), speedBars, textLine(rate+sep+contextLabel, meta), contextBar, textLine(contextNumber, meta))
	}
	// Preserve all three numbers before removing any, including in Split.
	for _, optional := range []*line{&speedBars, &cacheBar, &contextBar} {
		if out := build(); out.width() <= l.width {
			return out
		}
		*optional = nil
	}
	if out := build(); out.width() <= l.width {
		return out
	}
	cacheLabel, speedLabel, contextLabel = "", "", ""
	if out := build(); out.width() <= l.width {
		return out
	}
	sep, rate = " ", strings.TrimSuffix(rate, " tok/s")
	return build().clip(l.width)
}

func currentStatistics(s Snapshot) *llm.GenerationStatistics {
	stats := s.LastGeneration
	if stats != nil && stats.Model != "" && s.Selection != nil && stats.Model != s.Selection.Model {
		return nil
	}
	return stats
}

func gaugeBar(ratio float64, cells int, role colorRole, t Theme) line {
	filled := max(0, min(cells, int(math.Round(ratio*float64(cells)))))
	return textLine(t.symbol("▕", "|")+t.chrome(strings.Repeat("█", filled)+strings.Repeat("░", cells-filled))+t.symbol("▏", "|"), visualStyle(role))
}

func generationBars(s Snapshot, t Theme) line {
	history := append([]llm.GenerationStatistics(nil), s.SpeedHistory...)
	if stats := currentStatistics(s); stats != nil && len(history) == 0 {
		history = append(history, *stats)
	}
	if len(history) > 8 {
		history = history[len(history)-8:]
	}
	maximum := 0.0
	for _, stats := range history {
		if rate, known := stats.OutputTPS(); known {
			maximum = max(maximum, rate)
		}
	}
	var out line
	for _, stats := range history {
		rate, known := stats.OutputTPS()
		mark := t.symbol("—", "-")
		if known {
			level := 0
			if maximum > 0 {
				level = int(math.Round(rate / maximum * 6))
			}
			mark = string([]rune("▁▂▃▄▅▆▇")[level])
			if t.ASCII {
				mark = string([]rune(".:--==#")[level])
			}
		}
		out = joined(out, textLine(mark, visualStyle(stateMain)))
	}
	if len(out) > 0 {
		out = joined(out, textLine(" ", normal))
	}
	return out
}
