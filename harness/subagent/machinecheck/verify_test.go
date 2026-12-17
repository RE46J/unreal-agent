package machinecheck

import (
	"context"
	"encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMatch(t *testing.T) {
	for _, c := range []struct {
		pattern string
		name    string
		want    bool
	}{
		{"harness/**", "harness/a.go", true},
		{"harness/**", "harness/x/y.go", true},
		{"harness/**", "harnessx/a.go", false},
		{"**/*.go", "a.go", true},
		{"**/*.go", "x/y/a.go", true},
		{"**/*.go", "x/y/a.txt", false},
		{"docs/project/RESULT-*.md", "docs/project/RESULT-cost-down-20261208.md", true},
		{"docs/project/RESULT-*.md", "docs/project/BRIEF-cost-down-20261208.md", false},
		{"harness/", "harness/a.go", true},
		{"harness/", "harness/x/y.go", true},
		{"harness/", "internal/a.go", false},
		{"harness/subagent/machinecheck/verify.go", "harness/subagent/machinecheck/verify.go", true},
		{"harness/subagent/machinecheck/verify.go", "harness/subagent/machinecheck/verify_test.go", false},
		{"./harness/a.go", "harness/a.go", true},
		{"a/*.go", "a/b/c.go", false},
		{"a/[bc].go", "a/b.go", true},
		{"a/[bc].go", "a/d.go", false},
	} {
		if got := Match(c.pattern, c.name); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.pattern, c.name, got, c.want)
		}
	}
}

func shortHead(t *testing.T, dir string) string {
	t.Helper()
	return strings.TrimSpace(gitIn(t, dir, "rev-parse", "HEAD"))[:7]
}

func TestVerifyPassesInsideScope(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	write(t, dir, "a.txt", "one\n")
	gitIn(t, dir, "add", "a.txt")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	start := Snapshot(t.Context(), dir)
	if start.Error != "" {
		t.Fatalf("snapshot: %s", start.Error)
	}
	write(t, dir, "a.txt", "two\n")
	write(t, dir, "new.txt", "new\n")
	gitIn(t, dir, "add", "a.txt")
	gitIn(t, dir, "commit", "-q", "-m", "edit")

	result := Verify(t.Context(), dir, start, Check{Command: "true", Globs: []string{"*.txt"}})
	if !result.Passed || len(result.Reasons) != 0 {
		t.Fatalf("result = %+v", result)
	}
	if !slices.Equal(result.Changed, []string{"a.txt", "new.txt"}) {
		t.Fatalf("changed = %v", result.Changed)
	}
	if !slices.Equal(result.Commits, []string{shortHead(t, dir)}) {
		t.Fatalf("commits = %v, want %s", result.Commits, shortHead(t, dir))
	}
	if result.Command != "true" || result.Exit != 0 || result.NotRun != "" {
		t.Fatalf("command = %+v", result)
	}
}

func TestVerifyReportsChangesOutsideScopeWithoutRunning(t *testing.T) {
	for _, c := range []struct {
		name string
		act  func(dir string)
		want string
	}{
		{"committed", func(dir string) {
			write(t, dir, "out/evil.txt", "x\n")
			gitIn(t, dir, "add", "out/evil.txt")
			gitIn(t, dir, "commit", "-q", "-m", "outside")
		}, "outside the allowed paths: out/evil.txt"},
		{"untracked", func(dir string) {
			write(t, dir, "out/evil.txt", "x\n")
		}, "outside the allowed paths: out/evil.txt"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			gitIn(t, dir, "init", "-q")
			write(t, dir, "a.txt", "one\n")
			gitIn(t, dir, "add", "a.txt")
			gitIn(t, dir, "commit", "-q", "-m", "base")
			start := Snapshot(t.Context(), dir)
			c.act(dir)

			result := Verify(t.Context(), dir, start, Check{Command: "touch ran", Globs: []string{"*.txt"}})
			if result.Passed {
				t.Fatalf("passed with a change outside the scope: %+v", result)
			}
			if !slices.Contains(result.Reasons, c.want) {
				t.Fatalf("reasons = %v", result.Reasons)
			}
			if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
				t.Fatal("the command ran although the scope check failed")
			}
			if result.Exit != 0 || result.OutputTail != "" {
				t.Fatalf("command ran: %+v", result)
			}
		})
	}
}

func TestVerifyIgnoresChangesAlreadyThereAtStartUntilTouched(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	write(t, dir, "dirty.txt", "committed\n")
	gitIn(t, dir, "add", "dirty.txt")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	write(t, dir, "dirty.txt", "dirty before start\n")
	start := Snapshot(t.Context(), dir)
	if start.Error != "" {
		t.Fatalf("snapshot: %s", start.Error)
	}

	write(t, dir, "untouched.txt", "child work\n")
	result := Verify(t.Context(), dir, start, Check{Command: "true", Globs: []string{"*.txt"}})
	if !result.Passed {
		t.Fatalf("result = %+v", result)
	}
	if !slices.Equal(result.Changed, []string{"untouched.txt"}) {
		t.Fatalf("changed = %v", result.Changed)
	}

	write(t, dir, "dirty.txt", "dirty after start\n")
	result = Verify(t.Context(), dir, start, Check{Command: "true", Globs: []string{"*.txt"}})
	if !slices.Equal(result.Changed, []string{"dirty.txt", "untouched.txt"}) {
		t.Fatalf("changed = %v", result.Changed)
	}
}

func TestVerifyReadsPathsFromTheWorkRoot(t *testing.T) {
	top := t.TempDir()
	gitIn(t, top, "init", "-q")
	write(t, top, "sub/a.go", "package sub\n")
	write(t, top, "other/b.go", "package other\n")
	gitIn(t, top, "add", "sub/a.go", "other/b.go")
	gitIn(t, top, "commit", "-q", "-m", "base")
	dir := filepath.Join(top, "sub")
	start := Snapshot(t.Context(), dir)
	if start.Error != "" {
		t.Fatalf("snapshot: %s", start.Error)
	}

	write(t, top, "sub/a.go", "package sub\n\nvar A = 1\n")
	result := Verify(t.Context(), dir, start, Check{Command: "true", Globs: []string{"a.go"}})
	if !result.Passed {
		t.Fatalf("sub/a.go against a.go: %+v", result)
	}
	if !slices.Equal(result.Changed, []string{"sub/a.go"}) {
		t.Fatalf("changed = %v", result.Changed)
	}

	write(t, top, "other/b.go", "package other\n\nvar B = 1\n")
	result = Verify(t.Context(), dir, start, Check{Command: "true", Globs: []string{"a.go"}})
	if result.Passed {
		t.Fatalf("other/b.go passed: %+v", result)
	}
	if !slices.Contains(result.Reasons, "outside the allowed paths: other/b.go") {
		t.Fatalf("reasons = %v", result.Reasons)
	}
}

func TestVerifyReportsChangedHistory(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	write(t, dir, "a.txt", "base\n")
	gitIn(t, dir, "add", "a.txt")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	base := strings.TrimSpace(gitIn(t, dir, "rev-parse", "HEAD"))
	write(t, dir, "a.txt", "rewritten\n")
	gitIn(t, dir, "add", "a.txt")
	gitIn(t, dir, "commit", "-q", "-m", "will be dropped")
	start := Snapshot(t.Context(), dir)
	if start.Error != "" || start.Head == "" {
		t.Fatalf("snapshot: %+v", start)
	}

	gitIn(t, dir, "reset", "-q", "--hard", base)
	write(t, dir, "b.txt", "other\n")
	gitIn(t, dir, "add", "b.txt")
	gitIn(t, dir, "commit", "-q", "-m", "other history")

	result := Verify(t.Context(), dir, start, Check{Command: "touch ran", Globs: []string{"*"}})
	want := "history changed: " + start.Head + " is not an ancestor of HEAD"
	if result.Passed || !slices.Contains(result.Reasons, want) {
		t.Fatalf("result = %+v", result)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Fatal("the command ran although the history changed")
	}
}

func TestVerifyReportsGoTestsRemovedOrSkipped(t *testing.T) {
	const base = "package x\n\nfunc TestA(t *testing.T) {\n\ta := 1\n\tb := 2\n\tprintln(a, b)\n}\n\nfunc TestB(t *testing.T) {\n\tif false {\n\t\tt.Fatal(\"no\")\n\t}\n}\n"
	for _, c := range []struct {
		name    string
		content string
		want    []string
	}{
		{
			name:    "removed",
			content: "package x\n\nfunc TestA(t *testing.T) {\n\ta := 1\n\tb := 2\n\tprintln(a, b)\n}\n",
			want:    []string{"test removed: x_test.go: TestB"},
		},
		{
			name:    "renamed",
			content: "package x\n\nfunc TestA(t *testing.T) {\n\ta := 1\n\tb := 2\n\tprintln(a, b)\n}\n\nfunc TestC(t *testing.T) {\n\tif false {\n\t\tt.Fatal(\"no\")\n\t}\n}\n",
			want:    []string{"test removed: x_test.go: TestB"},
		},
		{
			name:    "skip added",
			content: "package x\n\nfunc TestA(t *testing.T) {\n\tt.Skip(\"flaky\")\n\ta := 1\n\tb := 2\n\tprintln(a, b)\n}\n\nfunc TestB(t *testing.T) {\n\tif false {\n\t\tt.Fatal(\"no\")\n\t}\n}\n",
			want:    []string{`skip added: x_test.go: t.Skip("flaky")`},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			gitIn(t, dir, "init", "-q")
			write(t, dir, "x_test.go", base)
			gitIn(t, dir, "add", "x_test.go")
			gitIn(t, dir, "commit", "-q", "-m", "base")
			start := Snapshot(t.Context(), dir)
			write(t, dir, "x_test.go", c.content)
			gitIn(t, dir, "add", "x_test.go")
			gitIn(t, dir, "commit", "-q", "-m", "child")

			result := Verify(t.Context(), dir, start, Check{Command: "touch ran", Globs: []string{"*"}})
			if result.Passed {
				t.Fatalf("passed: %+v", result)
			}
			if !slices.Equal(result.Reasons, c.want) {
				t.Fatalf("reasons = %v, want %v", result.Reasons, c.want)
			}
			if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
				t.Fatal("the command ran although a test changed")
			}
		})
	}
}

func TestVerifyAcceptsAMovedSkipLine(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	write(t, dir, "x_test.go", "package x\n\nfunc TestA(t *testing.T) {\n\ta := 1\n\tb := 2\n\tt.Skip(\"flaky\")\n\tprintln(a, b)\n}\n")
	gitIn(t, dir, "add", "x_test.go")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	start := Snapshot(t.Context(), dir)
	write(t, dir, "x_test.go", "package x\n\nfunc TestA(t *testing.T) {\n\tt.Skip(\"flaky\")\n\ta := 1\n\tb := 2\n\tprintln(a, b)\n}\n")
	gitIn(t, dir, "add", "x_test.go")
	gitIn(t, dir, "commit", "-q", "-m", "moved")

	result := Verify(t.Context(), dir, start, Check{Command: "true", Globs: []string{"*"}})
	if !result.Passed {
		t.Fatalf("a moved skip line failed: %+v", result)
	}
}

func TestVerifyReportsDeletedTestFile(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	write(t, dir, "x_test.go", "package x\n\nfunc TestA(t *testing.T) {}\n")
	gitIn(t, dir, "add", "x_test.go")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	start := Snapshot(t.Context(), dir)
	gitIn(t, dir, "rm", "-q", "x_test.go")
	gitIn(t, dir, "commit", "-q", "-m", "drop the tests")

	result := Verify(t.Context(), dir, start, Check{Command: "true", Globs: []string{"*"}})
	if result.Passed || !slices.Equal(result.Reasons, []string{"test file deleted: x_test.go"}) {
		t.Fatalf("result = %+v", result)
	}
}

func TestVerifyReportsPythonAndJSSkips(t *testing.T) {
	for _, c := range []struct {
		name    string
		file    string
		base    string
		content string
		want    string
	}{
		{
			name:    "python",
			file:    "test_x.py",
			base:    "import pytest\n\n\ndef test_a():\n    assert True\n",
			content: "import pytest\n\ndef test_a():\n    pytest.skip(\"later\")\n    assert True\n",
			want:    `skip added: test_x.py: pytest.skip("later")`,
		},
		{
			name:    "js",
			file:    "x.test.ts",
			base:    "it('a', () => {\n  expect(1).toBe(1)\n})\n",
			content: "it('a', () => {\n  expect(1).toBe(1)\n})\n\nit.only('b', () => {\n  expect(2).toBe(2)\n})\n",
			want:    "skip added: x.test.ts: it.only('b', () => {",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			gitIn(t, dir, "init", "-q")
			write(t, dir, c.file, c.base)
			gitIn(t, dir, "add", c.file)
			gitIn(t, dir, "commit", "-q", "-m", "base")
			start := Snapshot(t.Context(), dir)
			write(t, dir, c.file, c.content)
			gitIn(t, dir, "add", c.file)
			gitIn(t, dir, "commit", "-q", "-m", "child")

			result := Verify(t.Context(), dir, start, Check{Command: "touch ran", Globs: []string{"*"}})
			if result.Passed || !slices.Equal(result.Reasons, []string{c.want}) {
				t.Fatalf("result = %+v, want reason %q", result, c.want)
			}
			if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
				t.Fatal("the command ran although a skip was added")
			}
		})
	}
}

func TestVerifyKeepsTheCommandsStatusAndOutputTail(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	write(t, dir, "a.txt", "one\n")
	gitIn(t, dir, "add", "a.txt")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	start := Snapshot(t.Context(), dir)
	write(t, dir, "a.txt", "two\n")

	result := Verify(t.Context(), dir, start, Check{Command: "exit 3", Globs: []string{"*.txt"}})
	if result.Passed || result.Exit != 3 {
		t.Fatalf("result = %+v", result)
	}
	if !slices.Equal(result.Reasons, []string{"command exited with status 3"}) {
		t.Fatalf("reasons = %v", result.Reasons)
	}

	lines := "for i in $(seq 1 100); do echo line$i; done"
	result = Verify(t.Context(), dir, start, Check{Command: lines, Globs: []string{"*.txt"}})
	if !result.Passed {
		t.Fatalf("output command failed: %+v", result)
	}
	tail := splitLines(result.OutputTail)
	if len(tail) != 64 || tail[0] != "line37" || tail[63] != "line100" {
		t.Fatalf("tail = %d lines, first %q, last %q", len(tail), tail[0], tail[len(tail)-1])
	}
}

func TestVerifyDoesNotRunWithoutAStart(t *testing.T) {
	dir := t.TempDir()
	result := Verify(t.Context(), dir, Start{Error: "git status: boom"}, Check{Command: "touch ran", Globs: []string{"*"}})
	if result.Passed || result.NotRun == "" {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(result.NotRun, "git status: boom") {
		t.Fatalf("not run = %q", result.NotRun)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Fatal("the command ran without a start")
	}
}

func TestVerifyStopsTheCommandWithItsContext(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	write(t, dir, "a.txt", "one\n")
	gitIn(t, dir, "add", "a.txt")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	start := Snapshot(t.Context(), dir)
	write(t, dir, "a.txt", "two\n")

	// Cancel only after the shell has started its child. The git checks that
	// precede the command can take longer than a fixed delay on a busy runner.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	began := time.Now()
	// Keep the shell alive to reap its own child on TERM. Otherwise an
	// orphaned zombie can still answer kill -0 until the system reaps it.
	// The trap never signals the child: Verify must stop the whole group.
	const command = `trap 'wait "$child"; exit 143' TERM
sleep 30 &
child=$!
echo "$child"
: > ready
wait "$child"`
	done := make(chan Result, 1)
	go func() {
		done <- Verify(ctx, dir, start, Check{Command: command, Globs: []string{"*.txt"}})
	}()
	ready := filepath.Join(dir, "ready")
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case result := <-done:
			t.Fatalf("command ended before cancellation: %+v", result)
		case <-time.After(time.Millisecond):
		}
		if time.Since(began) > 5*time.Second {
			t.Fatal("command did not start")
		}
	}
	cancel()
	result := <-done
	if elapsed := time.Since(began); elapsed > 5*time.Second {
		t.Fatalf("stopping took %s", elapsed)
	}
	if result.Passed {
		t.Fatalf("a stopped command passed: %+v", result)
	}
	pid := strings.TrimSpace(result.OutputTail)
	if n, err := strconv.Atoi(pid); err != nil || n <= 0 {
		t.Fatalf("the command named no process: %+v", result)
	}
	if err := exec.Command("bash", "-c", `kill -0 "$1"`, "probe", pid).Run(); err == nil {
		t.Fatalf("the command's process %s outlived the stop", pid)
	}
}

func TestResultJSONKeepsExitAndDuration(t *testing.T) {
	encoded, err := json.Marshal(Result{Passed: true, Exit: 0, Duration: 1500 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `{"Passed":true,"Exit":0,"Duration":1500000000}` {
		t.Fatalf("json = %s", encoded)
	}
	var decoded Result
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.Passed || decoded.Exit != 0 || decoded.Duration != 1500*time.Millisecond {
		t.Fatalf("round trip = %+v", decoded)
	}
	if encoded, err := json.Marshal(Result{}); err != nil || string(encoded) != `{"Exit":0}` {
		t.Fatalf("empty = %s, %v", encoded, err)
	}
}
