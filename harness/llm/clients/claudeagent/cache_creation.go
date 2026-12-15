package claudeagent

import (
	"encoding/json/jsontext"
	"encoding/json/v2"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// Keep just the two optional counters. Raw is diagnostics, not extra input.
type cacheDetails struct {
	Creation cacheCreation `json:"cache_creation"`
}

func (c cacheCreation) raw() jsontext.Value {
	if c.Five == nil && c.Hour == nil {
		return nil
	}
	data, _ := json.Marshal(cacheDetails{c})
	return data
}

func creationFrom(u llm.Usage) cacheCreation {
	var d cacheDetails
	if len(u.Raw) != 0 {
		_ = json.Unmarshal(u.Raw, &d)
	}
	return d.Creation
}

// An unreported duration in a nonzero write cannot be added as a zero.
func (c cacheCreation) add(written int64, next *cacheCreation, more int64) cacheCreation {
	if next == nil {
		next = &cacheCreation{}
	}
	sum := func(a, b *int64) *int64 {
		if a == nil && written == 0 {
			return b
		}
		if b == nil && more == 0 {
			return a
		}
		if a == nil || b == nil {
			return nil
		}
		return new(*a + *b)
	}
	return cacheCreation{sum(c.Five, next.Five), sum(c.Hour, next.Hour)}
}

func (c cacheCreation) subtract(used cacheCreation) cacheCreation {
	diff := func(a, b *int64) *int64 {
		if a == nil || b == nil || *a < *b {
			return nil
		}
		return new(*a - *b)
	}
	return cacheCreation{diff(c.Five, used.Five), diff(c.Hour, used.Hour)}
}
