package analysis

import (
	"fmt"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

type exportUsageRef struct {
	offset     int64
	sequence   sessionstore.Sequence
	index      int
	compaction bool
}

// ApplyAt consumes a canonical item and remembers where to recover any raw
// usage that the old JSON export included. Only the selected root exports it.
func (n *TreeNode) ApplyAt(item sessionstore.Item, offset int64) {
	a := n.acc
	activities, compactions := len(a.activities), len(a.compactions)
	n.Apply(item)
	if a.childOnly || activities == len(a.activities) && compactions == len(a.compactions) {
		return
	}
	v, ok := item.Data.(sessionstore.HostRecord)
	if !ok {
		return
	}
	switch {
	case len(a.activities) > activities && v.Activity != nil && hasRawUsage(v.Activity.Usage):
		n.exportUsage = append(n.exportUsage, exportUsageRef{offset: offset, sequence: item.Sequence, index: activities})
	case len(a.compactions) > compactions && v.Context != nil && v.Context.Conversation != nil && hasRawUsage(v.Context.Conversation.Usage):
		n.exportUsage = append(n.exportUsage, exportUsageRef{offset: offset, sequence: item.Sequence, index: compactions, compaction: true})
	}
}

func hasRawUsage(u *llm.Usage) bool { return u != nil && len(u.Raw) > 0 }

// RestoreExport overlays the original usage JSON on a detached report from
// this node. read addresses the same committed log prefix as ApplyAt. Callers
// may discard the report after encoding it; neither the projection nor the
// input item is modified by restoration.
func (n *TreeNode) RestoreExport(r *Report, read func(offset int64) (sessionstore.Item, error)) error {
	for _, ref := range n.exportUsage {
		item, err := read(ref.offset)
		if err != nil {
			return fmt.Errorf("read analysis export usage at item %d: %w", ref.sequence, err)
		}
		v, ok := item.Data.(sessionstore.HostRecord)
		if !ok || item.Sequence != ref.sequence {
			return fmt.Errorf("analysis export usage does not match item %d", ref.sequence)
		}
		var dst **llm.Usage
		var original *llm.Usage
		if ref.compaction {
			if ref.index < len(r.Compactions) && v.Kind == sessionstore.HostContext && v.Context != nil && v.Context.Conversation != nil {
				dst, original = &r.Compactions[ref.index].Usage, v.Context.Conversation.Usage
			}
		} else if ref.index < len(r.Activities) && v.Kind == sessionstore.HostActivity && v.Activity != nil {
			dst, original = &r.Activities[ref.index].Usage, v.Activity.Usage
		}
		if dst == nil || *dst == nil || !hasRawUsage(original) {
			return fmt.Errorf("analysis export usage does not match item %d", ref.sequence)
		}
		u := **dst
		u.Raw = original.Raw.Clone()
		*dst = &u
	}
	return nil
}
