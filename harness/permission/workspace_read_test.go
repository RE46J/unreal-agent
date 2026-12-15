package permission

import (
	"os"
	"path/filepath"
	"testing"
)

// workspace is a folder with the files the table names, a symlink to a folder
// inside it and one to a folder outside it.
func workspace(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, path := range []string{"go.mod", "a.go", "b.go", "harness/native/read.go", "harness/deeper/c.go", "docs/tools.md", "internal/extraction/budget.go", "harness/permission/readonly_command_test.go"} {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("text\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(filepath.Dir(root), "outside-"+filepath.Base(root))
	if err := os.MkdirAll(outside, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("text\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "docs"), filepath.Join(root, "docs-alias")); err != nil {
		t.Fatal(err)
	}
	return root
}

// The rule of 2-1: one stage of cat, nl, head, sed -n 'N,Mp', grep, rg or find
// whose paths are all in the workspace is answered with read, grep or glob;
// everything else runs in the shell as it did.
func TestWorkspaceReadCommand(t *testing.T) {
	root := workspace(t)
	table := []struct {
		name    string
		command string
		guide   bool
	}{
		{"cat one file", "cat internal/extraction/budget.go", true},
		{"cat -n several files", "cat -n go.mod a.go", true},
		{"nl", "nl -ba harness/delegation/guidance.go", true},
		{"head -n", "head -n 50 harness/native/read.go", true},
		{"head -N", "head -50 a.go b.go", true},
		{"sed one range", "sed -n '1,200p' harness/native/read.go", true},
		{"sed range list", "sed -n '140,330p;400,420p' harness/native/native.go", true},
		{"sed single line", "sed -n '15p' a.go", true},
		{"grep one file", "grep -n 'func Test' harness/permission/readonly_command_test.go", true},
		{"grep recursive", "grep -rn 'DisallowedTools' internal/", true},
		{"grep joined options", "grep -RIn -A3 'ReadRoots' harness/", true},
		{"grep -A3 joined", "grep -nA3 -B1 -C2 pattern a.go", true},
		{"grep -A with a word", "grep -n -A 3 pattern a.go", true},
		{"grep -i -E -F", "grep -nE -i 'func (Test|Benchmark)' a.go", true},
		{"grep no path with -r", "grep -rn pattern", true},
		{"grep no path without -r runs", "grep pattern", false},
		{"rg with a path", "rg -n 'Pattern' harness", true},
		{"rg no path", "rg -n Pattern", true},
		{"rg -F -i -C", "rg -Fi -C2 pattern a.go", true},
		{"find name", "find . -name 'subagent_defaults.go'", true},
		{"find options", "find harness -maxdepth 2 -type f -name '*.go' -print", true},
		{"find path", "find -path ./cmd -print", true},
		{"leading cd", "cd " + root + " && sed -n '1,40p' go.mod", true},
		{"leading cd twice", "cd " + root + " && cd harness && cat native/read.go", true},
		{"leading cd relative", "cd harness && cat native/read.go", true},
		{"status of a file in a symlinked folder", "cat docs-alias/tools.md", true},

		{"tail runs", "tail -20 docs/tools.md", false},
		{"ls runs", "ls", false},
		{"wc runs", "wc -l a.go", false},
		{"awk runs", "awk 'NR>=10 && NR<=20' a.go", false},
		{"less runs", "less a.go", false},
		{"tree runs", "tree", false},
		{"jq runs", "jq . x.json", false},
		{"python runs", "python3 -c 'print(1)'", false},
		{"grep -c runs", "grep -c 'func ' harness/native/native.go", false},
		{"grep -l runs", "grep -l pattern a.go", false},
		{"grep -L runs", "grep -L pattern a.go", false},
		{"grep -o runs", "grep -o pattern a.go", false},
		{"grep -v runs", "grep -v pattern a.go", false},
		{"grep -q runs", "grep -q pattern a.go", false},
		{"grep -w runs", "grep -w pattern a.go", false},
		{"grep -x runs", "grep -x pattern a.go", false},
		{"grep -m runs", "grep -m 2 pattern a.go", false},
		{"grep -P runs", "grep -P pattern a.go", false},
		{"grep -e runs", "grep -e pattern a.go", false},
		{"grep --include runs", "grep -rn --include='*.go' pattern .", false},
		{"grep --exclude-dir runs", "grep -rn --exclude-dir=vendor pattern .", false},
		{"find -iname runs", "find . -iname 'x.go'", false},
		{"find -o runs", "find . -name a.go -o -name b.go", false},
		{"find -newer runs", "find . -newer a.go -name b.go", false},
		{"find -size runs", "find . -size +1k -name a.go", false},
		{"find -exec runs", "find . -name '*.go' -exec gofmt -l {} +", false},
		{"find -delete runs", "find . -name '*.tmp' -delete", false},
		{"find -prune runs", "find . -name vendor -prune -print", false},
		{"find -type d runs", "find . -type d -name sub", false},
		{"find without a name runs", "find .", false},
		{"sed pattern address runs", "sed -n '/re/,/re/p' a.go", false},
		{"sed last line runs", "sed -n '$p' a.go", false},
		{"sed without -n runs", "sed '1,5p' a.go", false},
		{"head -q runs", "head -q a.go", false},
		{"head negative runs", "head -n +5 a.go", false},
		{"tail -n runs", "tail -n 20 a.go", false},
		{"cat -A runs", "cat -A a.go", false},
		{"nl without a path runs", "nl", false},

		{"pipe runs", "grep -n 'foo' a.go | head -3", false},
		{"redirect runs", "sed -n '1,5p' a.go > out.txt", false},
		{"stderr redirect runs", "cat a.go 2>/dev/null", false},
		{"input redirect runs", "cat < a.go", false},
		{"semicolon runs", "cat a.go; cat b.go", false},
		{"and runs", "cat a.go && cat b.go", false},
		{"or runs", "cat a.go || cat b.go", false},
		{"background runs", "cat a.go &", false},
		{"newline runs", "cat a.go\ncat b.go", false},
		{"command substitution runs", "cat $(ls)", false},
		{"backtick runs", "cat `ls`", false},
		{"variable runs", "cat $HOME/x", false},
		{"subshell runs", "(cat a.go)", false},
		{"brace group runs", "{ cat a.go; }", false},
		{"glob runs", "cat *.go", false},
		{"question glob runs", "cat a?.go", false},
		{"bracket glob runs", "cat a[0-9].go", false},
		{"tilde runs", "cat ~/x", false},
		{"git runs", "git log --oneline -5", false},
		{"test runs", "go test ./harness/delegation/", false},
		{"grep path after -- runs", "grep -n pattern -- a.go", false},
		{"sed without a file runs", "sed -n '1,5p'", false},

		{"outside path runs", "cat /tmp/x.log", false},
		{"outside from cwd runs", "cat ../outside.txt", false},
		{"dot-dot to outside runs", "cat harness/../../x", false},
		{"symlink outside runs", "cat escape/secret.txt", false},
		{"cd outside runs", "cd /tmp && cat x", false},
		{"cd dot-dot outside runs", "cd .. && cat x", false},
		{"cd alone runs", "cd " + root, false},
		{"cd with a variable runs", "cd $HOME && cat x", false},
		{"absolute path inside", "cat " + filepath.Join(root, "go.mod"), true},
	}
	for _, test := range table {
		t.Run(test.name, func(t *testing.T) {
			if got := WorkspaceReadCommand(test.command, root, ""); got != test.guide {
				t.Fatalf("WorkspaceReadCommand(%q) = %v, want %v", test.command, got, test.guide)
			}
		})
	}
}

// The rule reads a relative path from the folder the shell starts in, and
// reports nothing it cannot place.
func TestWorkspaceReadCommandUsesTheStartingDirectory(t *testing.T) {
	root := workspace(t)
	harness := filepath.Join(root, "harness")
	for _, test := range []struct {
		command, base string
		guide         bool
	}{
		{"cat native/read.go", harness, true},
		{"cat ../../x", harness, false}, // above the workspace
		{"cat ../go.mod", filepath.Join(harness, "native"), true},
		{"cat native/read.go", "", true},
	} {
		if got := WorkspaceReadCommand(test.command, root, test.base); got != test.guide {
			t.Fatalf("WorkspaceReadCommand(%q, base %q) = %v, want %v", test.command, test.base, got, test.guide)
		}
	}
	if WorkspaceReadCommand("cat a.go", "", "") {
		t.Fatal("a command without a workspace was accepted")
	}
	if WorkspaceReadCommand("", root, "") {
		t.Fatal("an empty command was accepted")
	}
}

// The sentence is one shape with the route's tool names in the middle.
func TestWorkspaceReadMessageNamesTheRouteTools(t *testing.T) {
	got := WorkspaceReadMessage("Use Read, Grep or Glob instead, and put several independent Read calls in one response.")
	want := "Bash was not run: this command only reads or searches files in the workspace. Use Read, Grep or Glob instead, and put several independent Read calls in one response. Use Bash for git, builds, tests and scripts, and for paths outside the workspace."
	if got != want {
		t.Fatalf("message = %q", got)
	}
}
