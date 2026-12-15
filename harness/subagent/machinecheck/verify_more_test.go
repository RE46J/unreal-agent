package machinecheck

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestVerifyCountsPathsBeyondTheListedOnes(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	write(t, dir, "keep/a.txt", "one\n")
	gitIn(t, dir, "add", "keep/a.txt")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	start := Snapshot(t.Context(), dir)
	for i := range 25 {
		write(t, dir, fmt.Sprintf("out/%02d.txt", i), "x\n")
	}

	result := Verify(t.Context(), dir, start, Check{Command: "true", Globs: []string{"keep/*"}})
	if result.Passed || len(result.Reasons) != 1 {
		t.Fatalf("result = %+v", result)
	}
	reason := result.Reasons[0]
	if !strings.HasPrefix(reason, "outside the allowed paths: out/00.txt, out/01.txt, ") {
		t.Fatalf("reason = %q", reason)
	}
	if !strings.HasSuffix(reason, "and 5 more") {
		t.Fatalf("reason = %q", reason)
	}
	if strings.Count(reason, ".txt") != outsidePathLimit {
		t.Fatalf("listed %d paths in %q", strings.Count(reason, ".txt"), reason)
	}
}

func TestVerifyComparesWithAnEmptyTreeWhenTheStartHadNoCommit(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	start := Snapshot(t.Context(), dir)
	if start.Error != "" || start.Head != "" {
		t.Fatalf("start = %+v", start)
	}
	write(t, dir, "a.txt", "one\n")
	gitIn(t, dir, "add", "a.txt")
	gitIn(t, dir, "commit", "-q", "-m", "first")

	result := Verify(t.Context(), dir, start, Check{Command: "true", Globs: []string{"*.txt"}})
	if !result.Passed {
		t.Fatalf("result = %+v", result)
	}
	if !slices.Equal(result.Changed, []string{"a.txt"}) {
		t.Fatalf("changed = %v", result.Changed)
	}
	if !slices.Equal(result.Commits, []string{shortHead(t, dir)}) {
		t.Fatalf("commits = %v, want %s", result.Commits, shortHead(t, dir))
	}
}

// A work root reached through a symlink keeps every change inside the allowed
// paths: git reports the top with the link resolved, so the work root is
// resolved before the two are compared.
func TestVerifyComparesASymlinkedWorkRootWithTheResolvedTop(t *testing.T) {
	real := t.TempDir()
	gitIn(t, real, "init", "-q")
	write(t, real, "sub/a.txt", "one\n")
	gitIn(t, real, "add", "sub/a.txt")
	gitIn(t, real, "commit", "-q", "-m", "base")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Join(real, "sub"), link); err != nil {
		t.Fatal(err)
	}
	start := Snapshot(t.Context(), link)
	if start.Error != "" {
		t.Fatalf("snapshot: %s", start.Error)
	}

	write(t, real, "sub/a.txt", "two\n")
	result := Verify(t.Context(), link, start, Check{Command: "true", Globs: []string{"a.txt"}})
	if !result.Passed {
		t.Fatalf("result = %+v", result)
	}
	if !slices.Equal(result.Changed, []string{"sub/a.txt"}) {
		t.Fatalf("changed = %v", result.Changed)
	}
}

func TestVerifyReportsAnUntrackedTestFileThatSkips(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	write(t, dir, "a.txt", "one\n")
	gitIn(t, dir, "add", "a.txt")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	start := Snapshot(t.Context(), dir)
	write(t, dir, "x_test.go", "package x\n\nfunc TestA(t *testing.T) {\n\tt.Skip(\"flaky\")\n}\n")

	result := Verify(t.Context(), dir, start, Check{Command: "touch ran", Globs: []string{"*"}})
	if result.Passed || !slices.Equal(result.Reasons, []string{`skip added: x_test.go: t.Skip("flaky")`}) {
		t.Fatalf("result = %+v", result)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Fatal("the command ran although a skip was added")
	}
}
