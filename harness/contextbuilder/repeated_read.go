package contextbuilder

import (
	"crypto/sha256"
	"fmt"

	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/record"
)

// Scope references to the exact visible projection. Nothing from an earlier
// window, a historical tool rewrite or a different provider can satisfy a read.
type visibleReads map[[32]byte]record.Locator

func (b *builder) forgetProjection() {
	clear(b.derived)
	clear(b.reads)
}

func (b *builder) noteRead(call llm.ToolCall) {
	if call.Name != string(contextstate.ShowRecord) && call.Name != string(contextstate.FindRecord) {
		delete(b.readCalls, call.CallID)
		return
	}
	if b.readCalls == nil {
		b.readCalls = make(map[string][32]byte)
	}
	b.readCalls[call.CallID] = sha256.Sum256([]byte(call.Name + "\x00" + call.Arguments))
}

// Only identical, successful, unabridged public pages qualify. Calls still
// execute (find results may change), and the canonical receipt is untouched.
func (b *builder) projectRead(seen *visibleReads, u contextengine.Unit, items []llm.Item) []llm.Item {
	if len(items) != 1 || u.Source.Sequence == 0 || u.Source.Sequence < b.forkSequence || b.windowSource.session == "" {
		return items
	}
	r, ok := items[0].Data.(llm.ToolResult)
	if !ok || (r.State != llm.ToolResultSucceeded && !(r.State == llm.ToolResultUnknown && b.receiptInfo[u.ID].completed)) || len(r.Output) != 1 || r.Output[0].Kind != llm.ToolResultText || b.blockedCalls[r.CallID] {
		return items
	}
	key, ok := b.readCalls[r.CallID]
	original, wasResult := u.Item.Data.(llm.ToolResult)
	if !ok || !wasResult || len(original.Output) != 1 || original.Output[0] != r.Output[0] {
		return items
	}
	h := sha256.New()
	h.Write(key[:])
	h.Write([]byte(r.Output[0].Value))
	digest := [32]byte(h.Sum(nil))
	if *seen == nil {
		*seen = make(visibleReads)
	}
	if first, ok := (*seen)[digest]; ok {
		text := fmt.Sprintf("[Identical page already in this context. First receipt: %s]", first)
		if textWeight(text) < textWeight(r.Output[0].Value) {
			r.Output = []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: text}}
			items[0].Data = r
		}
	} else {
		(*seen)[digest] = record.Item(string(b.windowSource.session), uint64(u.Source.Sequence))
	}
	return items
}
