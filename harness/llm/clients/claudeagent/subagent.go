package claudeagent

import "github.com/unreallabsai/unreal-agent/harness/llm/clients/clihost"

// monitorNote tells Claude that Claude Code's own Monitor tool does not wait
// for Unreal's children.
const monitorNote = "Claude Code Monitor is unavailable."

// The Host's commands and the delegation guidance live in clihost, which the
// Copilot CLI route shares; these keep claudeagent's names.

func subagentCommand(command, cli string) bool { return clihost.SubagentCommand(command, cli) }

func literalSessionCommand(command, cli string, groups ...string) bool {
	return clihost.LiteralSessionCommand(command, cli, groups...)
}

func currentSubagentCommand(command, cli string) (string, bool) {
	return clihost.CurrentSubagentCommand(command, cli)
}

func currentSessionCommand(command, cli string, groups ...string) (string, bool) {
	return clihost.CurrentSessionCommand(command, cli, groups...)
}

func subagentCommandPath(s SubagentCLI) string { return clihost.CommandPath(s) }

func sessionCommandAvailable(s SubagentCLI) bool { return clihost.SessionCommandAvailable(s) }

func subagentPrompt(s SubagentCLI) string { return clihost.Prompt(s, monitorNote) }

func subagentWait(command string) bool { return clihost.SubagentWait(command) }
