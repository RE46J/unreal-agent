package tui

import (
	"sort"

	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// Canonical entries are identified by history sequence and their position
// within that record. Ordinal -1 identifies the in-flight draft.
type scrollEntryID struct {
	sequence sessionstore.Sequence
	ordinal  int
}

// Only the draft identity is needed from the previous frame, not its text.
type draftScrollID struct {
	generation     string
	turn           session.TurnID
	epoch, attempt uint64
}

func scrollDraft(s Snapshot) draftScrollID {
	if p := s.Progress; p != nil && p.Mode == "streaming" {
		return draftScrollID{s.Generation, p.TurnID, p.Epoch, p.Attempt}
	}
	return draftScrollID{}
}

type scrollEntryRange struct {
	id         scrollEntryID
	start, end int // half-open range of visual rows
}

type scrollAnchor struct {
	id           scrollEntryID
	line, height int
}

func topScrollAnchor(c *conversationCache, scroll, room int) scrollAnchor {
	end := len(c.rows) - min(scroll, max(0, len(c.rows)-room))
	start := max(0, end-room)
	// A viewport can start in a gap or a non-entry row. In that case take
	// the first visible entry, not a row outside the viewport.
	i := sort.Search(len(c.entryRanges), func(i int) bool { return c.entryRanges[i].end > start })
	if i < len(c.entryRanges) && start < end && c.entryRanges[i].start < end {
		r := c.entryRanges[i]
		return scrollAnchor{r.id, max(0, start-r.start), r.end - r.start}
	}
	return scrollAnchor{}
}

func (a scrollAnchor) resized(c *conversationCache, f Frame) (int, bool) {
	if a.height == 0 {
		return 0, false
	}
	for _, r := range c.entryRanges {
		if r.id == a.id {
			line := int(int64(a.line) * int64(r.end-r.start) / int64(a.height))
			return min(f.ScrollMax, max(0, f.ScrollMax-r.start-line)), true
		}
	}
	return 0, false
}
