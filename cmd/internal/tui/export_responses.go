package tui

import (
	"context"
	"io"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// Scan one page in canonical order. A zero limit requests a complete prefix,
// also used for readers without compaction metadata. Return the omitted prefix.
func scanResponses(ctx context.Context, r Reader, id session.ID, through sessionstore.Sequence, limit int, visit func(host.HistoryItem, int)) (sessionstore.Sequence, error) {
	var page *host.HistoryPage
	var err error
	if limit > 0 {
		page, err = publicPage(ctx, r, id, through+1, limit)
		if err != nil {
			return 0, err
		}
	}
	var earlier sessionstore.Sequence
	turns := make(map[session.TurnID]int)
	const internal = -1
	if page != nil && page.Older {
		earlier = page.Items[0].Sequence - 1
		if c := page.CopyContext; c != nil {
			for _, turn := range c.InternalTurns {
				turns[turn] = internal
			}
		}
	}
	number := 0
	apply := func(item host.HistoryItem) bool {
		switch item.Kind {
		case sessionstore.ItemTurn:
			if turn, ok := item.Data.(session.Turn); ok {
				// Only number turns when the complete prefix is known.
				if earlier == 0 {
					number++
				}
				turns[turn.ID] = number
				if turn.Type == session.TurnCompaction {
					turns[turn.ID] = internal
				}
			}
		case sessionstore.ItemHostRecord:
			if record, ok := item.Data.(sessionstore.HostRecord); ok && isPublicReply(record) {
				visit(item, 0)
			}
		case sessionstore.ItemModelResponse:
			if response, ok := item.Data.(sessionstore.ModelResponse); ok && turns[response.TurnID] != internal {
				for _, output := range response.Response.Output {
					if _, ok := publicAgentPart(output); ok {
						visit(item, turns[response.TurnID])
						break
					}
				}
			}
		}
		return true
	}
	if page == nil {
		if err := readHistory(ctx, r, id, 0, through, apply); err != nil {
			return 0, exportFailure(ctx, err, "history_unavailable")
		}
	} else {
		for _, item := range page.Items {
			apply(item)
		}
	}
	return earlier, nil
}

// Filter the candidate only after choosing it: a protected latest response
// must never silently select an older answer.
func responseBody(item host.HistoryItem) string {
	switch data := item.Data.(type) {
	case sessionstore.HostRecord:
		if isPublicReply(data) {
			return exportText(data.Reply.Text)
		}
	case sessionstore.ModelResponse:
		return publicAgentText(data)
	}
	return ""
}

func responseChoicesPage(ctx context.Context, r Reader, id session.ID, through sessionstore.Sequence, limit int) ([]ResponseChoice, sessionstore.Sequence, error) {
	var choices []ResponseChoice
	collect := func(item host.HistoryItem, number int) {
		if text := responseBody(item); text != "" {
			preview := strings.Join(strings.Fields(clipBytes(text, 512)), " ")
			if len(preview) > 240 {
				preview = clipBytes(preview, 240) + "…"
			} else if len(text) > 512 {
				preview += "…"
			}
			choices = append(choices, ResponseChoice{item.Sequence, number, strings.Clone(preview)})
		}
	}
	for {
		earlier, err := scanResponses(ctx, r, id, through, limit, collect)
		if err != nil {
			return nil, 0, err
		}
		if earlier == 0 || len(choices) > 0 {
			slices.Reverse(choices)
			return choices, earlier, nil
		}
		through = earlier
	}
}

// ResponseChoices retains the complete listing for non-interactive callers.
func ResponseChoices(ctx context.Context, r Reader, id session.ID, through sessionstore.Sequence) ([]ResponseChoice, error) {
	choices, _, err := responseChoicesPage(ctx, r, id, through, 0)
	return choices, err
}

func loadExportPicker(ctx context.Context, r Reader, id session.ID, through sessionstore.Sequence) (*Picker, error) {
	choices, earlier, err := responseChoicesPage(ctx, r, id, through, historyPageItems)
	if err != nil {
		return nil, err
	}
	p := responseExportPicker(choices)
	p.CopyBefore, p.CopyOlder = earlier+1, earlier > 0
	return p, nil
}

func loadOlderPublicPicker(ctx context.Context, r Reader, id session.ID, p *Picker, delta int) (*Picker, error) {
	if p.Kind == "copy" {
		return loadOlderCopyPicker(ctx, r, id, p, delta)
	}
	older, err := loadExportPicker(ctx, r, id, p.CopyBefore-1)
	if err != nil {
		return nil, err
	}
	n := *p
	n.Responses = append(slices.Clone(p.Responses), older.Responses...)
	n.Options = append(slices.Clone(p.Options), older.Options...)
	n.CopyBefore, n.CopyOlder = older.CopyBefore, older.CopyOlder
	n.move(delta)
	return &n, nil
}

// LastResponseText returns the most recent public answer from the fixed tail.
func LastResponseText(ctx context.Context, r Reader, id session.ID, through sessionstore.Sequence) (string, error) {
	// Start small for the common case; widen if the tail has only tool events.
	limit := 8
	for {
		var last host.HistoryItem
		earlier, err := scanResponses(ctx, r, id, through, limit, func(item host.HistoryItem, _ int) { last = item })
		if err != nil {
			return "", err
		}
		if last.Sequence != 0 {
			text := responseBody(last)
			if text == "" {
				return "", &ExportError{Code: "response_not_exportable"}
			}
			return text, nil
		}
		if earlier == 0 {
			return "", &ExportError{Code: "no_responses"}
		}
		through, limit = earlier, historyPageItems
	}
}

func responseText(ctx context.Context, r Reader, id session.ID, choice ResponseChoice) (string, error) {
	var text string
	_, err := scanResponses(ctx, r, id, choice.Sequence, 1, func(item host.HistoryItem, _ int) {
		if item.Sequence == choice.Sequence {
			text = responseBody(item)
		}
	})
	if err != nil {
		return "", err
	}
	if text == "" {
		return "", &ExportError{Code: "response_unavailable"}
	}
	return text, nil
}

func ExportLastResponse(ctx context.Context, r Reader, id session.ID, through sessionstore.Sequence, dir string) (string, error) {
	text, err := LastResponseText(ctx, r, id, through)
	if err != nil {
		return "", err
	}
	return writeResponse(ctx, dir, text)
}

// ExportResponse rereads the selected canonical record, never its preview.
func ExportResponse(ctx context.Context, r Reader, id session.ID, choice ResponseChoice, dir string) (string, error) {
	text, err := responseText(ctx, r, id, choice)
	if err != nil {
		return "", err
	}
	return writeResponse(ctx, dir, text)
}

func writeResponse(ctx context.Context, dir, text string) (string, error) {
	return writeMarkdown(ctx, dir, "response", func(w io.Writer) error {
		_, err := io.WriteString(w, text)
		return err
	})
}
