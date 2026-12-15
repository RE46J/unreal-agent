package machinecheck

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotRecordsHeadAndChangedPaths(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	write(t, dir, "tracked.txt", "committed\n")
	write(t, dir, "gone.txt", "will be deleted\n")
	gitIn(t, dir, "add", "tracked.txt", "gone.txt")
	gitIn(t, dir, "commit", "-q", "-m", "initial")
	head := strings.TrimSpace(gitIn(t, dir, "rev-parse", "HEAD"))

	write(t, dir, "tracked.txt", "changed\n")
	if err := os.Remove(filepath.Join(dir, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "new.txt", "new file\n")
	if err := os.MkdirAll(filepath.Join(dir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	start := Snapshot(t.Context(), dir)
	if start.Error != "" {
		t.Fatalf("snapshot error: %s", start.Error)
	}
	if start.Head != head {
		t.Fatalf("head = %q, want %q", start.Head, head)
	}
	if len(start.Files) != 3 {
		t.Fatalf("files = %v", start.Files)
	}
	for name, content := range map[string]string{"tracked.txt": "changed\n", "new.txt": "new file\n"} {
		want := strings.TrimSpace(gitIn(t, dir, "hash-object", "--no-filters", name))
		if start.Files[name] != want {
			t.Fatalf("%s = %q, want %q", name, start.Files[name], want)
		}
		_ = content
	}
	if start.Files["gone.txt"] != "deleted" {
		t.Fatalf("deleted file = %q", start.Files["gone.txt"])
	}
	var names []string
	for name := range start.Files {
		names = append(names, name)
	}
	slices.Sort(names)
	if strings.Join(names, ",") != "gone.txt,new.txt,tracked.txt" {
		t.Fatalf("paths = %v", names)
	}
}

func TestSnapshotReportsNonRepositoryAndUnbornHead(t *testing.T) {
	if start := Snapshot(t.Context(), t.TempDir()); start.Error == "" {
		t.Fatalf("non-repository recorded no error: %+v", start)
	}
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	write(t, dir, "untracked.txt", "x\n")
	start := Snapshot(t.Context(), dir)
	if start.Error != "" || start.Head != "" {
		t.Fatalf("unborn head = %+v", start)
	}
}

func TestParseStatusSplitsEntries(t *testing.T) {
	paths, err := parseStatus([]byte(" M a.txt\x00?? new file.txt\x00 D gone.txt\x00"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(paths, "|") != "a.txt|new file.txt|gone.txt" {
		t.Fatalf("paths = %q", paths)
	}
	if _, err := parseStatus([]byte("garbage")); err == nil {
		t.Fatal("malformed entry accepted")
	}
	if paths, err := parseStatus(nil); err != nil || len(paths) != 0 {
		t.Fatalf("empty status = %q, %v", paths, err)
	}
}
