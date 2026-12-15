package copilotagent

import (
	"context"
	"os"
	"path/filepath"
)

// The CLI reads AGENTS.md and CLAUDE.md in every folder from the git root down
// to its working directory, and nothing above the root (1.0.121, 2026-12-07).
// As on Claude Code's route (claudeagent ancestorInstructionSettings), only
// the files above the working directory are turned off; the working
// directory's own, the user's and the plugins' stay. The CLI names the root's
// and the in-between folders' files with location "repository", and the
// working directory's with "working-directory" only when the root is above
// it: when the working directory is the root, its own files are
// "repository" too, so nothing is turned off then.

// excludeAncestorInstructions turns off the instruction sources above the
// working directory for this session, before the prompt is sent. It runs on
// every request because whether a resumed session keeps the setting is
// unknown. A failed call leaves the sources on and says so in one line.
func (c *Client) excludeAncestorInstructions(ctx context.Context, t *turn) error {
	if !gitRootAbove(c.config.Directory) {
		return nil
	}
	var listed instructionSources
	err := t.p.call(ctx, methodInstructions, sessionRef{SessionID: t.session}, &listed)
	if err == nil {
		var ids []string
		for _, source := range listed.Sources {
			if source.Location == "repository" && source.ID != "" {
				ids = append(ids, source.ID)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		update := optionsUpdateParams{SessionID: t.session, Instructions: &instructionOptions{DisabledSources: ids}}
		err = t.p.call(ctx, methodOptionsUpdate, update, nil)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		t.notice("instructions", "Copilot CLI が作業フォルダより上の階の AGENTS.md・CLAUDE.md を読んでいます（外せませんでした: "+clip(err.Error(), 300)+"）")
	}
	return nil
}

// gitRootAbove reports whether the nearest folder holding .git (a folder, or
// a file in a worktree) is above dir rather than dir itself.
func gitRootAbove(dir string) bool {
	dir = filepath.Clean(dir)
	if hasGit(dir) {
		return false
	}
	for parent := filepath.Dir(dir); parent != dir; parent = filepath.Dir(dir) {
		if hasGit(parent) {
			return true
		}
		dir = parent
	}
	return false
}

func hasGit(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}
