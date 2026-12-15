package host

import (
	"encoding/json/v2"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/internal/displaytext"
)

// HistoryWork summarizes a contiguous folded background run. Prefix pointers
// share one run inside the Host; only the run crossing a page boundary is sent.
// Through lets the terminal add new live entries without counting the prefix
// again, while Turns preserves deduplication across that boundary.
type HistoryWork struct {
	Entries, Tools int
	Turns          []session.TurnID
	Reports        []session.ID
	Through        sessionstore.Sequence
}

// displayEntry is one chat entry, reduced to what the folded run needs. Text
// is cleaned only when it may start with a marker. For the main agent, body
// says whether the chat shows text, folded counts its own tool runs, and kept
// counts the child dispatches that stay in the chat as chips.
type displayEntry struct {
	role, text, peer, kind string
	turn                   session.TurnID
	body                   bool
	folded, kept           int
}

// displayPart folds like the terminal's chat: children's messages and the main
// agent's own tool runs join the run. The main agent's text, a child dispatch,
// the user's input and host or error rows end it, in every turn.
func (s *Session) displayPart(e displayEntry, sequence sessionstore.Sequence) {
	h := &s.historyState
	switch e.role {
	case "you":
		h.Background = false
		h.Attention = nil
	case "peer":
		h.Background = true
		if e.kind == "ready" {
			return
		}
	case "agent":
		if message, ok := displaytext.Attention(e.text); ok {
			h.Attention = append(h.Attention, strings.Clone(message))
		}
	}
	if e.role == "peer" || e.folded > 0 {
		if s.historyWorkCurrent == nil {
			s.historyWorkCurrent = &HistoryWork{}
			s.historyWorkTurns = map[session.TurnID]bool{}
			s.historyWorkReports = map[session.ID]bool{}
		}
		work := s.historyWorkCurrent
		work.Entries++
		work.Tools += e.folded
		work.Through = sequence
		if e.turn != "" && !s.historyWorkTurns[e.turn] {
			s.historyWorkTurns[e.turn] = true
			work.Turns = append(work.Turns, e.turn)
		}
		if e.peer != "" && !s.historyWorkReports[session.ID(e.peer)] {
			s.historyWorkReports[session.ID(e.peer)] = true
			work.Reports = append(work.Reports, session.ID(e.peer))
		}
	}
	// Only a response with nothing but the main agent's own tool runs keeps
	// the run going.
	if e.role == "peer" || e.role == "agent" && e.folded > 0 && e.kept == 0 && !e.body {
		return
	}
	s.historyWorkCurrent = nil
	s.historyWorkTurns = nil
	s.historyWorkReports = nil
}

// displayBody reports whether the chat shows a non-empty message. A safe
// leading rune survives cleaning, so an ordinary message is decided without
// sanitizing or copying its body.
func displayBody(text string) bool {
	r, _ := utf8.DecodeRuneInString(text)
	if text != "" && len(text) <= displaytext.MessageBytes && (r == '\n' || r == '\t' || !displaytext.UnsafeRune(r)) {
		return true
	}
	return displaytext.Message(text) != ""
}

// chatChip reports a call that the chat keeps as a chip: a child dispatch, or
// Claude Code's own Agent tool. Other tool runs fold into the run.
func chatChip(call llm.ToolCall) bool {
	if call.Name == "SubagentStart" {
		return true
	}
	if call.Name != "claude_code" || len(call.Arguments) > 1<<20 {
		return false
	}
	var o struct {
		Tool string `json:"tool"`
	}
	if json.Unmarshal([]byte(call.Arguments), &o) != nil {
		return false
	}
	name, _, _ := strings.Cut(strings.TrimSpace(o.Tool), " ")
	return name == "Agent"
}

// observeDisplay folds the same visible roles as the terminal, without retaining
// response bodies. Configuration, turns and statuses do not break a folded run.
func (s *Session) observeDisplay(item sessionstore.Item) {
	part := func(e displayEntry) {
		s.displayPart(e, item.Sequence)
	}
	switch d := item.Data.(type) {
	case inbox.Input:
		switch d.Kind {
		case inbox.InputExternal:
			var text string
			if json.Unmarshal(d.Payload, &text) == nil {
				part(displayEntry{role: "you"})
			}
		case inbox.InputPeer:
			if peer, err := d.DecodePeerMessage(); err == nil {
				part(displayEntry{role: "peer", peer: peer.Sender, kind: peer.Kind})
			}
		case inbox.InputCrash:
			part(displayEntry{role: "host"})
		case inbox.InputControl:
			if control, err := d.DecodeControlMessage(); err == nil {
				switch control.Mode {
				case inbox.DispatchOperation:
					e := displayEntry{role: "agent", folded: 1}
					if control.Parameters.(inbox.OperationIntent).ToolName == "SubagentStart" {
						e.folded, e.kept = 0, 1
					}
					part(e)
				case inbox.StopHard, inbox.StopWhenIdle, inbox.InterruptAgent, inbox.CancelChildren, inbox.CancelOperation:
					part(displayEntry{role: "host"})
				case inbox.UpdateSettings:
					if control.Parameters.(inbox.Settings).ReasoningEffort != "" {
						part(displayEntry{role: "host"})
					}
				}
			}
		}
	case sessionstore.HostRecord:
		if d.Kind == sessionstore.HostReply && d.Reply != nil && d.Reply.Text != "" {
			// A reply is the agent's spoken answer, so it ends any folded
			// background run like an agent message does.
			e := displayEntry{role: "agent", body: true}
			if first, _ := utf8.DecodeRuneInString(strings.TrimLeftFunc(d.Reply.Text, unicode.IsSpace)); first == '【' || displaytext.UnsafeRune(first) {
				e.text = displaytext.Message(d.Reply.Text)
			}
			part(e)
		}
		if a := d.Activity; a != nil && a.Kind == llm.ActivityModelFailure {
			part(displayEntry{role: "error"})
		} else if a != nil && a.Kind == llm.ActivityFastUnsupported {
			part(displayEntry{role: "host"})
		}
		if d.Kind == sessionstore.HostContext && d.Context != nil && d.Context.Conversation != nil {
			r := d.Context.Conversation
			if r.Compacted || r.Interrupted || r.Error != "" {
				part(displayEntry{role: "host"})
			}
		}
	case sessionstore.ModelResponse:
		var messages []displayEntry
		folded, kept := 0, 0
		s.historyToolScopes.Observe(d.Response.Output)
		for _, output := range d.Response.Output {
			if s.historyToolScopes.Nested(output) {
				continue
			}
			if message, ok := output.Data.(llm.Message); ok && output.Type == llm.ItemMessage && (message.Role == "" || message.Role == llm.RoleAssistant) && (message.Phase == "" || message.Phase == "commentary" || message.Phase == "final" || message.Phase == "final_answer") {
				e := displayEntry{role: "agent", turn: d.TurnID, body: displayBody(message.Text)}
				// Only a leading 【要確認】 needs the cleaned text.
				first, _ := utf8.DecodeRuneInString(strings.TrimLeftFunc(message.Text, unicode.IsSpace))
				if first == '【' || displaytext.UnsafeRune(first) {
					e.text = displaytext.Message(message.Text)
				}
				messages = append(messages, e)
			}
			if call, ok := output.Data.(llm.ToolCall); ok {
				if chatChip(call) {
					kept++
				} else {
					folded++
				}
			}
		}
		if len(messages) == 0 && folded+kept > 0 {
			messages = append(messages, displayEntry{role: "agent", turn: d.TurnID})
		}
		// The response's calls belong to its last message, as in the chat.
		if n := len(messages); n > 0 {
			messages[n-1].folded, messages[n-1].kept = folded, kept
		}
		for _, e := range messages {
			part(e)
		}
		if d.Response.Failure != nil {
			part(displayEntry{role: "error"})
		}
	}
}
