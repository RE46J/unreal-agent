package claudeagent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// keepAlivePrompt is the whole message a cache keep-alive sends. It and
// noSessionPersistence are the only differences from the real turn, so Claude
// Code reads the same prefix and extends the parent's prompt cache.
const keepAlivePrompt = "Unreal Agent cache keep-alive. Reply with exactly: OK"

// keepAliveDenied answers every tool request of a cache keep-alive: its only
// purpose is to read the cached prefix again.
const keepAliveDenied = "cache keep-alive: tools are not run"

// keepAliveReason marks the usage of a cache keep-alive, which is not a turn.
const keepAliveReason = "cache_keepalive"

// noSessionPersistence keeps a cache keep-alive out of Claude Code's own
// record of the conversation.
const noSessionPersistence = "--no-session-persistence"

// Idle keeps the parent's Claude prompt cache warm while children work: it
// resumes the conversation of the last real call with the same model, effort,
// system prompt, tools and environment, sends one fixed message that runs no
// tool, and records no part of the conversation (only its usage). The
// conversation lock keeps it from overlapping a real turn. Nothing is retried
// or created here: a conversation Claude Code no longer has is left to expire.
func (c *Client) Idle(ctx context.Context, request llm.Request, opt llm.RequestOptions) {
	skip := func(reason string) {
		slog.Info("Claude Code cache keep-alive skipped", "session", opt.Identity.SessionID, "turn", opt.Identity.TurnID, "reason", reason)
	}
	if opt.Identity.SessionID == "" {
		skip("missing_session")
		return
	}
	base := sessionUUID(c.config.Namespace, opt.Identity.SessionID)
	session, reason := c.keepAliveConversation(request, opt, base)
	if reason != "" {
		skip(reason)
		return
	}
	unlock, err := c.lockConversation(ctx, base)
	if err != nil {
		skip("canceled_waiting_for_conversation")
		return
	}
	defer unlock()
	if ctx.Err() != nil {
		skip("canceled")
		return
	}
	id := fmt.Sprintf("%s:keepalive:%d", opt.Identity.TurnID, time.Now().Unix())
	wait := cliUpdateWait{path: c.config.Binary}
	if _, err = c.run(ctx, request, keepAliveOptions(opt, id), base, session, true, keepAlivePrompt, &wait, runKeepAlive); err != nil && ctx.Err() == nil {
		slog.Warn("Claude Code cache keep-alive ended without a turn", "session", opt.Identity.SessionID, "turn", id, "reason", keepAliveFailure(err))
	}
}

// keepAliveConversation picks the conversation the last real call used. A
// window's own binding decides; without a window the Session's conversation
// does. An unknown conversation, or another window's, is no reason to start
// one, and the binding is never rewritten here.
func (c *Client) keepAliveConversation(request llm.Request, opt llm.RequestOptions, base string) (id, skipReason string) {
	if request.Window == nil {
		return c.conversationID(base, opt), ""
	}
	binding := opt.ConversationBindings[c.providerID()]
	if binding.ID == "" {
		return "", "missing_binding"
	}
	if binding.Boundary != request.Window.Boundary {
		return "", "window_mismatch"
	}
	return binding.ID, ""
}

// keepAliveOptions keeps the Host's recording of usage and drops everything
// that would run a tool, record the conversation or show the reply.
func keepAliveOptions(opt llm.RequestOptions, id string) llm.RequestOptions {
	opt.Identity.TurnID = id
	opt.Progress = nil
	opt.Tools, opt.BeginTools, opt.Steering, opt.AfterToolBatch = nil, nil, nil, nil
	opt.RecordConversation, opt.RecordConversationBinding = nil, nil
	return opt
}

// keepAliveFailure names why a keep-alive did not complete, for the one line
// the log keeps.
func keepAliveFailure(err error) string {
	var started *startError
	var unavailable *cliUnavailable
	var coded *Error
	switch {
	case errors.As(err, &started):
		return started.kind
	case errors.As(err, &unavailable):
		return "cli_unavailable"
	case errors.As(err, &coded):
		return coded.Code
	}
	return "failed"
}
