package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/llm"
)

func subscriptionWindows(s Snapshot, u UIState) []analysis.SubscriptionWindow {
	if len(s.SubscriptionUsage)+len(u.Viewer.SubscriptionUsage) == 0 {
		return nil
	}
	usage := slices.Clone(s.SubscriptionUsage)
	usage.Merge(u.Viewer.SubscriptionUsage)
	return footerWindows(analysis.SubscriptionWindows(usage, u.Now))
}

// footerWindows keeps the windows the footer shows. The Copilot CLI route
// records its premium requests as the month and nothing else, so a chat or
// completion allowance an older record carried is left out here (U21, U32).
func footerWindows(windows []analysis.SubscriptionWindow) []analysis.SubscriptionWindow {
	out := windows[:0]
	for _, w := range windows {
		if w.Provider == "github-copilot" && w.Window != "monthly" {
			continue
		}
		out = append(out, w)
	}
	return out
}

// subscriptionBar fits complete windows and shows a provider name once per
// group, including when the first window of that provider does not fit. It
// shows only what is left; reset times stay in the analysis view (2026-11-29).
// A window whose seat has no cap says 無制限, one the turn could not read says
// 不明, and an allowance that may be exceeded says 超過可 once it is used up.
func subscriptionBar(windows []analysis.SubscriptionWindow, theme Theme, width int) line {
	var out line
	var provider string
	for _, w := range windows {
		label := subscriptionWindowLabel(w, theme)
		var text string
		switch {
		case w.UsedPercent != nil:
			text = fmt.Sprintf("%s %s%.0f%%", label, theme.symbol("残り", "left "), remainingPercent(*w.UsedPercent))
			if w.Status == llm.SubscriptionOverageAllowed && remainingPercent(*w.UsedPercent) == 0 {
				text += " " + theme.symbol("超過可", "overage ok")
			}
		case w.State == "stale":
			text = label + " " + theme.symbol("—", "-")
		case w.Status == llm.SubscriptionUnlimited:
			text = label + " " + theme.symbol("無制限", "unlimited")
		case w.Status == llm.SubscriptionUnknown && !w.ObservedAt.IsZero():
			text = label + " " + theme.symbol("不明", "unknown")
		default:
			continue
		}
		if w.Provider != provider {
			text = analysis.SubscriptionProviderName(w.Provider) + " " + text
		}
		part := textLine(theme.symbol(" · ", " / ")+strings.Join(strings.Fields(text), " "), meta)
		if part.width() <= width {
			out = append(out, part...)
			width -= part.width()
			provider = w.Provider
		}
	}
	return out
}

func subscriptionWindowLabel(w analysis.SubscriptionWindow, theme Theme) string {
	week := theme.symbol("週", "7d")
	if w.Provider == "claude" {
		if model := llm.ClaudeWeeklyModel(w.Window); model != "" {
			first, size := utf8.DecodeRuneInString(model)
			return string(unicode.ToUpper(first)) + model[size:] + week
		}
	}
	switch w.Window {
	case "five_hour":
		return "5h"
	case "seven_day":
		return week
	case "monthly":
		return theme.symbol("月", "month")
	case "seven_day_opus":
		return "Opus" + week
	case "seven_day_sonnet":
		return "Sonnet" + week
	case "overage":
		return theme.symbol("超過", "extra")
	}
	if w.WindowMinutes != nil {
		switch *w.WindowMinutes {
		case 300:
			return "5h"
		case 10080:
			return week
		default:
			return fmt.Sprintf("%dm", *w.WindowMinutes)
		}
	}
	switch w.Window {
	case "primary":
		return "P"
	case "secondary":
		return "S"
	default:
		return w.Window
	}
}

func nextSubscriptionReset(s Snapshot, u UIState) time.Time {
	var next time.Time
	for _, observations := range []llm.SubscriptionObservations{s.SubscriptionUsage, u.Viewer.SubscriptionUsage} {
		for _, o := range observations {
			if (o.UsedPercent != nil || !o.PercentInvalidatedAt.IsZero()) && o.ResetsAt.After(u.Now) && (next.IsZero() || o.ResetsAt.Before(next)) {
				next = o.ResetsAt
			}
		}
	}
	return next
}

// remainingPercent shows what is left of a window, clamped to 0–100.
func remainingPercent(used float64) float64 {
	return min(100, max(0, 100-used))
}
