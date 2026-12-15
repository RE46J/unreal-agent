// Package copilotagent runs the official GitHub Copilot CLI on the user's own
// Copilot subscription login as an Unreal route. Unreal speaks the CLI's
// JSON-RPC protocol 4 over stdio (`copilot --headless --stdio`), one process
// per request, and answers the CLI's permission requests itself. No MCP server,
// SDK or mod is involved (U4).
package copilotagent

import "github.com/unreallabsai/unreal-agent/harness/credential"

// ProviderID is the Copilot route in /model.
const ProviderID = "github-copilot"

// Error says why the Copilot CLI could not do what Unreal asked. Message is
// the CLI's own short reason when it gave one.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string {
	if e.Message == "" {
		return "Copilot CLI: " + e.Code
	}
	return "Copilot CLI: " + e.Code + ": " + e.Message
}

func (e *Error) Unwrap() error {
	if e.Code == "external_reauth_required" {
		return &credential.Error{Code: e.Code}
	}
	return nil
}

func (e *Error) ContextOverflow() bool { return e.Code == "context_length_exceeded" }
