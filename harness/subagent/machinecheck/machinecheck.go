// Package machinecheck records the state of the work root when a child starts
// and checks the work the child left behind: the commits and files it changed,
// that every change is inside the allowed paths, that no test was removed or
// skipped, and that the check command passes. The harness decides from that
// instead of taking the child's word for it.
package machinecheck

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Start is the work root before the child's process started: its commit, and
// every path git status reported with the content it had then.
type Start struct {
	Head  string            `json:",omitzero"`
	Files map[string]string `json:",omitzero"`
	Error string            `json:",omitzero"`
}

// Snapshot records dir. A directory that is not a git work tree, or a git
// command that fails, is reported in Error; the start is not refused for it.
func Snapshot(ctx context.Context, dir string) Start {
	top, err := gitTop(ctx, dir)
	if err != nil {
		return Start{Error: "git rev-parse --show-toplevel: " + err.Error()}
	}
	start := Start{}
	if start.Head, err = gitHead(ctx, dir); err != nil {
		return Start{Error: "git rev-parse HEAD: " + err.Error()}
	}
	entries, err := readStatus(ctx, dir)
	if err != nil {
		return Start{Error: "git status: " + err.Error()}
	}
	if len(entries) == 0 {
		return start
	}
	files, err := fileStates(ctx, dir, top, entries)
	if err != nil {
		return Start{Error: err.Error()}
	}
	start.Files = files
	return start
}

// gitTop is the absolute path of the work tree's top, which git status reports
// its paths against.
func gitTop(ctx context.Context, dir string) (string, error) {
	out, _, err := run(ctx, dir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	top := strings.TrimSpace(string(out))
	if top == "" {
		return "", errors.New("empty work tree")
	}
	return top, nil
}

// gitHead is the current commit. A repository without a commit has none, which
// is not an error.
func gitHead(ctx context.Context, dir string) (string, error) {
	head, code, err := run(ctx, dir, nil, "rev-parse", "--verify", "--quiet", "HEAD")
	switch {
	case err == nil:
		return strings.TrimSpace(string(head)), nil
	case code == 1:
		// A repository without a commit reports 1 here; anything else failed.
		return "", nil
	default:
		return "", err
	}
}

// statusEntry is one path git status reported, with its two-letter code.
type statusEntry struct {
	code string
	path string
}

// readStatus lists every path git status reports, relative to the work tree's
// top.
func readStatus(ctx context.Context, dir string) ([]statusEntry, error) {
	out, _, err := run(ctx, dir, nil, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames")
	if err != nil {
		return nil, err
	}
	return statusEntries(out)
}

// fileStates maps each reported path to the content it has now: the hash of a
// regular file, "deleted" for a path that is gone, "dir" for a directory.
func fileStates(ctx context.Context, dir, top string, entries []statusEntry) (map[string]string, error) {
	files := make(map[string]string, len(entries))
	var hashed []string
	for _, entry := range entries {
		info, err := os.Stat(filepath.Join(top, filepath.FromSlash(entry.path)))
		switch {
		case os.IsNotExist(err):
			files[entry.path] = "deleted"
		case err != nil:
			return nil, fmt.Errorf("stat %s: %w", entry.path, err)
		case info.IsDir():
			files[entry.path] = "dir"
		default:
			hashed = append(hashed, entry.path)
		}
	}
	if len(hashed) > 0 {
		digests, err := hashObjects(ctx, dir, top, hashed)
		if err != nil {
			return nil, err
		}
		for i, path := range hashed {
			files[path] = digests[i]
		}
	}
	return files, nil
}

// hashObjects asks git for the content hashes of the given paths in one call.
// The paths are relative to the work tree's top, as git status reported them,
// while hash-object reads them from the process directory: join the two.
func hashObjects(ctx context.Context, dir, top string, paths []string) ([]string, error) {
	absolutes := make([]string, len(paths))
	for i, path := range paths {
		absolutes[i] = filepath.Join(top, filepath.FromSlash(path))
	}
	out, _, err := run(ctx, dir, []byte(strings.Join(absolutes, "\n")+"\n"), "hash-object", "--no-filters", "--stdin-paths")
	if err != nil {
		return nil, fmt.Errorf("git hash-object: %w", err)
	}
	digests := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(digests) != len(paths) {
		return nil, fmt.Errorf("git hash-object returned %d hashes for %d paths", len(digests), len(paths))
	}
	return digests, nil
}

// statusEntries splits porcelain v1 -z output into its entries. Renames are
// asked for as separate entries, so each entry is "<XY> <path>".
func statusEntries(out []byte) ([]statusEntry, error) {
	var entries []statusEntry
	for entry := range bytes.SplitSeq(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		if len(entry) < 4 || entry[2] != ' ' {
			return nil, fmt.Errorf("unexpected git status entry %q", entry)
		}
		entries = append(entries, statusEntry{code: string(entry[:2]), path: string(entry[3:])})
	}
	return entries, nil
}

// parseStatus is the paths of porcelain v1 -z output.
func parseStatus(out []byte) ([]string, error) {
	entries, err := statusEntries(out)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		paths = append(paths, entry.path)
	}
	return paths, nil
}

// run runs git in dir and returns its output and exit code. Every call keeps
// the optional lock off, so reading git state never rewrites the index that
// another process may be writing.
func run(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, int, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		}
		if detail := strings.TrimSpace(stderr.String()); detail != "" {
			return stdout.Bytes(), code, errors.New(detail)
		}
		return stdout.Bytes(), code, err
	}
	return stdout.Bytes(), 0, nil
}
