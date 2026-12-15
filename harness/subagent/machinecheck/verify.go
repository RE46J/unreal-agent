package machinecheck

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// outputTailLines is how much of the check command's output is kept.
	outputTailLines = 64
	// outsidePathLimit is how many paths a scope reason lists before counting
	// the rest.
	outsidePathLimit = 20
)

// Check is what the parent asked the harness to verify: the command to run in
// the work root when the child ends, and the globs of the paths it may change.
type Check struct {
	Command string
	Globs   []string
}

// Result is what the harness found. Exit is kept even when it is 0, so a run
// that passed shows the status the command returned; every other field is
// left out when it is empty.
type Result struct {
	Passed     bool          `json:",omitzero"`
	NotRun     string        `json:",omitzero"` // why the check was not run at all
	Reasons    []string      `json:",omitzero"` // why the work did not pass
	Changed    []string      `json:",omitzero"` // relative to the work tree's top, sorted
	Commits    []string      `json:",omitzero"` // short hashes, oldest first
	Command    string        `json:",omitzero"`
	Exit       int           `json:"Exit"`
	Duration   time.Duration `json:",omitzero"`
	OutputTail string        `json:",omitzero"`
}

// json/v2 has no default representation for a time.Duration, so the result
// carries whole nanoseconds instead.
type resultJSON struct {
	Passed     bool     `json:",omitzero"`
	NotRun     string   `json:",omitzero"`
	Reasons    []string `json:",omitzero"`
	Changed    []string `json:",omitzero"`
	Commits    []string `json:",omitzero"`
	Command    string   `json:",omitzero"`
	Exit       int      `json:"Exit"`
	Duration   int64    `json:",omitzero"`
	OutputTail string   `json:",omitzero"`
}

func (r Result) MarshalJSON() ([]byte, error) {
	return json.Marshal(resultJSON{
		Passed:     r.Passed,
		NotRun:     r.NotRun,
		Reasons:    r.Reasons,
		Changed:    r.Changed,
		Commits:    r.Commits,
		Command:    r.Command,
		Exit:       r.Exit,
		Duration:   int64(r.Duration),
		OutputTail: r.OutputTail,
	})
}

func (r *Result) UnmarshalJSON(data []byte) error {
	var v resultJSON
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*r = Result{
		Passed:     v.Passed,
		NotRun:     v.NotRun,
		Reasons:    v.Reasons,
		Changed:    v.Changed,
		Commits:    v.Commits,
		Command:    v.Command,
		Exit:       v.Exit,
		Duration:   time.Duration(v.Duration),
		OutputTail: v.OutputTail,
	}
	return nil
}

// Verify checks the work a child left in dir against the state it started
// from: that the history still descends from it, that every changed file is
// one of the allowed globs, that no test was removed or skipped, and that the
// check command passes. The command runs only when everything before it
// passed; the parent is woken for any reason.
func Verify(ctx context.Context, dir string, start Start, check Check) Result {
	result := Result{Command: check.Command}
	if start.Error != "" {
		result.NotRun = "the work root was not recorded at start: " + start.Error
		return result
	}
	top, err := gitTop(ctx, dir)
	if err != nil {
		result.Reasons = []string{"cannot inspect the work root: " + err.Error()}
		return result
	}
	if start.Head != "" {
		if reason := historyChange(ctx, dir, start.Head); reason != "" {
			result.Reasons = append(result.Reasons, reason)
			return result
		}
	}
	commits, err := commitsSince(ctx, dir, start.Head)
	if err != nil {
		result.Reasons = []string{"cannot list the commits: " + err.Error()}
		return result
	}
	result.Commits = commits
	changed, err := changedFiles(ctx, dir, top, start)
	if err != nil {
		result.Reasons = []string{"cannot compare the work root with its start: " + err.Error()}
		return result
	}
	result.Changed = changed
	if outside := outsideAllowed(dir, top, check.Globs, changed); len(outside) > 0 {
		result.Reasons = append(result.Reasons, outsideReason(outside))
	}
	tests, err := testReasons(ctx, dir, top, start, changed)
	if err != nil {
		result.Reasons = append(result.Reasons, "cannot read the tests' changes: "+err.Error())
	}
	result.Reasons = append(result.Reasons, tests...)
	if len(result.Reasons) > 0 {
		return result
	}
	runCommand(ctx, dir, &result)
	result.Passed = result.NotRun == "" && len(result.Reasons) == 0
	return result
}

// historyChange reports why the start commit is no longer in the history of
// HEAD, or "" when it still is.
func historyChange(ctx context.Context, dir, head string) string {
	_, code, err := run(ctx, dir, nil, "merge-base", "--is-ancestor", head, "HEAD")
	if code == 0 {
		return ""
	}
	reason := "history changed: " + head + " is not an ancestor of HEAD"
	if code != 1 && err != nil {
		reason += " (" + err.Error() + ")"
	}
	return reason
}

// commitsSince is the short hash of every commit made after head, oldest
// first. Without a start commit it is every commit in the repository.
func commitsSince(ctx context.Context, dir, head string) ([]string, error) {
	revisions := "HEAD"
	switch {
	case head != "":
		revisions = head + "..HEAD"
	default:
		if current, err := gitHead(ctx, dir); err != nil {
			return nil, err
		} else if current == "" {
			return nil, nil
		}
	}
	out, _, err := run(ctx, dir, nil, "rev-list", "--reverse", revisions)
	if err != nil {
		return nil, err
	}
	var commits []string
	for revision := range strings.Lines(string(out)) {
		revision = strings.TrimSpace(revision)
		if revision != "" {
			commits = append(commits, revision[:min(7, len(revision))])
		}
	}
	return commits, nil
}

// changedFiles are the paths the child changed, relative to the work tree's
// top: the files its commits touched, the paths git status reports whose
// content differs from the start or that are new, and the paths the start
// reported that are no longer reported.
func changedFiles(ctx context.Context, dir, top string, start Start) ([]string, error) {
	changed := map[string]bool{}
	committed, err := committedFiles(ctx, dir, start.Head)
	if err != nil {
		return nil, err
	}
	for _, name := range committed {
		changed[name] = true
	}
	entries, err := readStatus(ctx, dir)
	if err != nil {
		return nil, err
	}
	current, err := fileStates(ctx, dir, top, entries)
	if err != nil {
		return nil, err
	}
	for name, state := range current {
		if was, ok := start.Files[name]; !ok || was != state {
			changed[name] = true
		}
	}
	for name := range start.Files {
		if _, ok := current[name]; !ok {
			changed[name] = true
		}
	}
	names := make([]string, 0, len(changed))
	for name := range changed {
		names = append(names, name)
	}
	slices.Sort(names)
	return names, nil
}

// committedFiles are the paths that differ between the start commit and HEAD,
// relative to the work tree's top. A start without a commit is compared with
// the empty tree.
func committedFiles(ctx context.Context, dir, head string) ([]string, error) {
	from := head
	if from == "" {
		current, err := gitHead(ctx, dir)
		if err != nil {
			return nil, err
		}
		if current == "" {
			return nil, nil
		}
		empty, _, err := run(ctx, dir, nil, "hash-object", "-t", "tree", "/dev/null")
		if err != nil {
			return nil, fmt.Errorf("git hash-object -t tree /dev/null: %w", err)
		}
		from = strings.TrimSpace(string(empty))
	}
	out, _, err := run(ctx, dir, nil, "diff", "--name-only", "-z", "--no-renames", from, "HEAD")
	if err != nil {
		return nil, err
	}
	var names []string
	for name := range strings.SplitSeq(string(out), "\x00") {
		if name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// outsideAllowed lists the changed paths that no glob covers. The globs are
// read from the work root, while the paths come from the work tree's top, and
// the work root may be a directory below the top; a change outside the work
// root is never inside it.
func outsideAllowed(dir, top string, globs []string, changed []string) []string {
	prefix, inScope := workRootPrefix(top, dir)
	var outside []string
	for _, name := range changed {
		relative, ok := withinPrefix(prefix, name)
		if !inScope || !ok || !allowed(globs, relative) {
			outside = append(outside, name)
		}
	}
	return outside
}

// workRootPrefix is dir relative to the work tree's top, so git's paths can be
// read as paths from the work root. A dir outside the top has no prefix.
// git reports the top with symlinks resolved, while dir may keep them (macOS
// /var below /private/var), so dir is resolved before the two are compared.
func workRootPrefix(top, dir string) (string, bool) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
		absolute = resolved
	}
	relative, err := filepath.Rel(top, absolute)
	if err != nil {
		return "", false
	}
	relative = filepath.ToSlash(relative)
	switch {
	case relative == ".":
		return "", true
	case relative == "..", strings.HasPrefix(relative, "../"):
		return "", false
	default:
		return relative, true
	}
}

func allowed(globs []string, name string) bool {
	return slices.ContainsFunc(globs, func(glob string) bool { return Match(glob, name) })
}

// outsideReason names the paths outside the allowed ones, in one line.
func outsideReason(paths []string) string {
	const reason = "outside the allowed paths: "
	if len(paths) > outsidePathLimit {
		return reason + strings.Join(paths[:outsidePathLimit], ", ") +
			fmt.Sprintf(" and %d more", len(paths)-outsidePathLimit)
	}
	return reason + strings.Join(paths, ", ")
}

// change is what a file gained and lost.
type change struct {
	added   []string
	removed []string
}

// testReasons reports every test the child removed, skipped, or deleted. The
// tests are the changed files whose names say they hold tests.
func testReasons(ctx context.Context, dir, top string, start Start, changed []string) ([]string, error) {
	entries, err := readStatus(ctx, dir)
	if err != nil {
		return nil, err
	}
	codes := make(map[string]string, len(entries))
	for _, entry := range entries {
		codes[entry.path] = entry.code
	}
	var reasons []string
	for _, name := range changed {
		kind := testKind(name)
		if kind == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(top, filepath.FromSlash(name))); os.IsNotExist(err) {
			reasons = append(reasons, "test file deleted: "+name)
			continue
		}
		diff, err := fileChange(ctx, top, start.Head, name, codes[name])
		if err != nil {
			return reasons, err
		}
		reasons = append(reasons, removedTests(kind, name, diff)...)
		reasons = append(reasons, skippedTests(kind, name, diff)...)
	}
	return reasons, nil
}

// testKind names the language whose tests the path holds, or "" when it holds
// none.
func testKind(name string) string {
	base := path.Base(name)
	switch {
	case strings.HasSuffix(base, "_test.go"):
		return "go"
	case base == "conftest.py",
		strings.HasSuffix(base, "_test.py"),
		strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py"):
		return "python"
	}
	extension := strings.TrimPrefix(path.Ext(base), ".")
	if !slices.Contains([]string{"js", "jsx", "ts", "tsx", "mjs", "cjs"}, extension) {
		return ""
	}
	if strings.Contains("/"+name, "/__tests__/") ||
		strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") {
		return "js"
	}
	return ""
}

// fileChange is what the file gained and lost since the start. An untracked
// file, and a start without a commit, has every line as gained.
func fileChange(ctx context.Context, top, head, name, code string) (change, error) {
	if head == "" || code == "??" {
		data, err := os.ReadFile(filepath.Join(top, filepath.FromSlash(name)))
		if err != nil {
			return change{}, err
		}
		return change{added: splitLines(string(data))}, nil
	}
	// The diff runs at the work tree's top, which the path is relative to.
	out, _, err := run(ctx, top, nil, "diff", "-U0", "--no-renames", head, "--", name)
	if err != nil {
		return change{}, err
	}
	return parseDiff(string(out)), nil
}

// parseDiff reads a -U0 diff's added and removed lines. Only the body counts:
// everything before the first hunk is a header.
func parseDiff(text string) change {
	var diff change
	body := false
	for line := range strings.Lines(text) {
		line = strings.TrimSuffix(line, "\n")
		switch {
		case strings.HasPrefix(line, "@@"):
			body = true
		case !body:
			continue
		case strings.HasPrefix(line, "+"):
			diff.added = append(diff.added, line[1:])
		case strings.HasPrefix(line, "-"):
			diff.removed = append(diff.removed, line[1:])
		}
	}
	return diff
}

func splitLines(text string) []string {
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// removedTests are the tests a file lost without gaining them back.
func removedTests(kind, name string, diff change) []string {
	added := map[string]bool{}
	for _, line := range diff.added {
		for _, test := range testNames(kind, line) {
			added[test] = true
		}
	}
	var reasons []string
	reported := map[string]bool{}
	for _, line := range diff.removed {
		for _, test := range testNames(kind, line) {
			if added[test] || reported[test] {
				continue
			}
			reported[test] = true
			reasons = append(reasons, "test removed: "+name+": "+test)
		}
	}
	return reasons
}

var (
	goTestName     = regexp.MustCompile(`\bfunc\s+((?:Test|Benchmark|Fuzz|Example)\w*)`)
	pythonTestName = regexp.MustCompile(`(?:async\s+)?def\s+(test_\w+)`)
	jsTestCall     = regexp.MustCompile(`\b(?:it|test)\s*\(\s*`)
)

// testNames are the tests a line declares: a Go test function, a Python test,
// or a JS/TS test's title.
func testNames(kind, line string) []string {
	switch kind {
	case "go":
		if match := goTestName.FindStringSubmatch(line); match != nil {
			return []string{match[1]}
		}
	case "python":
		if match := pythonTestName.FindStringSubmatch(line); match != nil {
			return []string{match[1]}
		}
	case "js":
		if title, ok := jsTestTitle(line); ok {
			return []string{title}
		}
	}
	return nil
}

// jsTestTitle is the title of an it( or test( call: the string between the
// quotes that follow the call's opening parenthesis.
func jsTestTitle(line string) (string, bool) {
	call := jsTestCall.FindStringIndex(line)
	if call == nil {
		return "", false
	}
	rest := line[call[1]:]
	if rest == "" {
		return "", false
	}
	quote := rest[0]
	if quote != '\'' && quote != '"' && quote != '`' {
		return "", false
	}
	end := strings.IndexByte(rest[1:], quote)
	if end < 0 {
		return "", false
	}
	return rest[1 : 1+end], true
}

var (
	goSkipMarkers     = regexp.MustCompile(`\.Skip(?:f|Now)?\(`)
	pythonSkipMarkers = regexp.MustCompile(`pytest\.skip\(|@pytest\.mark\.skip|unittest\.skip|\.skipTest\(`)
	jsSkipMarkers     = regexp.MustCompile(`\b(?:it|test|describe)\.(?:skip|only)\(|\bx(?:it|test|describe)\(`)
)

func isSkipMarker(kind, line string) bool {
	switch kind {
	case "go":
		return goSkipMarkers.MatchString(line)
	case "python":
		return pythonSkipMarkers.MatchString(line)
	case "js":
		return jsSkipMarkers.MatchString(line)
	}
	return false
}

// skippedTests are the skip marks a file gained and did not lose. A marker
// that merely moved keeps the same count on both sides and is not reported.
func skippedTests(kind, name string, diff change) []string {
	added := map[string]int{}
	var order []string
	for _, line := range diff.added {
		if !isSkipMarker(kind, line) {
			continue
		}
		if added[line] == 0 {
			order = append(order, line)
		}
		added[line]++
	}
	removed := map[string]int{}
	for _, line := range diff.removed {
		if isSkipMarker(kind, line) {
			removed[line]++
		}
	}
	var reasons []string
	for _, line := range order {
		if added[line] > removed[line] {
			reasons = append(reasons, "skip added: "+name+": "+strings.TrimSpace(line))
		}
	}
	return reasons
}

// runCommand runs the check command in dir and records its status, its time,
// and the end of its output.
func runCommand(ctx context.Context, dir string, result *Result) {
	started := time.Now()
	cmd := exec.CommandContext(ctx, "bash", "-c", result.Command)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	isolate(cmd)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	err := cmd.Run()
	result.Duration = time.Since(started)
	if ctx.Err() != nil {
		// The group was already told to stop; make sure nothing outlives it.
		killGroup(cmd)
	}
	result.OutputTail = tailLines(output.String(), outputTailLines)
	if err == nil {
		return
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		result.Exit = -1
		result.Reasons = append(result.Reasons, "command could not run: "+err.Error())
		return
	}
	result.Exit = exit.ExitCode()
	result.Reasons = append(result.Reasons, fmt.Sprintf("command exited with status %d", result.Exit))
}

// tailLines keeps the last limit lines of text.
func tailLines(text string, limit int) string {
	lines := splitLines(text)
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return strings.Join(lines, "\n")
}
