package subagent

import (
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/permission"
)

func TestMachineCheckValidateAndGlobs(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check MachineCheck
		ok    bool
		globs []string
	}{
		{"unset", MachineCheck{}, true, nil},
		{"paths only", MachineCheck{Paths: "a.go"}, false, []string{"a.go"}},
		{"single", MachineCheck{Command: "go test ./...", Paths: "a.go"}, true, []string{"a.go"}},
		{"deep", MachineCheck{Command: "make check", Paths: "docs/**/*.md"}, true, []string{"docs/**/*.md"}},
		{"trailing slash", MachineCheck{Command: "make check", Paths: "pkg/"}, true, []string{"pkg/"}},
		{"separators", MachineCheck{Command: "make check", Paths: "a.go, b/*.go\n c/**\n\n"}, true, []string{"a.go", "b/*.go", "c/**"}},
		{"empty command", MachineCheck{Command: "  \t", Paths: "a.go"}, false, []string{"a.go"}},
		{"no glob", MachineCheck{Command: "make check", Paths: " ,\n"}, false, nil},
		{"absolute", MachineCheck{Command: "make check", Paths: "/etc/passwd"}, false, []string{"/etc/passwd"}},
		{"parent", MachineCheck{Command: "make check", Paths: "a/../../b"}, false, []string{"a/../../b"}},
		{"bad pattern", MachineCheck{Command: "make check", Paths: "a/["}, false, []string{"a/["}},
		{"backslash", MachineCheck{Command: "make check", Paths: `a\b`}, false, []string{`a\b`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.check.Validate()
			if (err == nil) != tc.ok {
				t.Fatalf("Validate() = %v, want ok=%t", err, tc.ok)
			}
			if got := tc.check.Globs(); strings.Join(got, "|") != strings.Join(tc.globs, "|") {
				t.Fatalf("Globs() = %q", got)
			}
		})
	}
}

func TestMachineCheckRenderingAndComparability(t *testing.T) {
	root := t.TempDir()
	child := ChildConfig{
		Workspace: root, Policy: permission.Config{FilesystemUnrestricted: true, NetworkUnrestricted: true, ProcessMode: permission.ProcessUnrestricted},
	}
	check := MachineCheck{Command: "make check", Paths: "a.go, b/**"}
	with := newBrief(child, BriefFields{MachineCheck: check}, root, "", permission.FullAccess).Render("")
	for _, want := range []string{
		"machine_check: Command: make check\nAllowed paths: a.go, b/**\nAfter you finish, the harness runs this command in the work root and checks that every file you changed matches an allowed path and that no test was removed or skipped.",
	} {
		if !strings.Contains(with, want) {
			t.Fatalf("brief missing %q\n%s", want, with)
		}
	}
	without := newBrief(child, BriefFields{}, root, "", permission.FullAccess).Render("")
	if strings.Contains(without, "machine_check") {
		t.Fatalf("unset machine check rendered\n%s", without)
	}
	same := BriefFields{MachineCheck: MachineCheck{Command: "make check", Paths: "a.go, b/**"}}
	copied := BriefFields{MachineCheck: MachineCheck{Command: "make check", Paths: "a.go, b/**"}}
	other := BriefFields{MachineCheck: MachineCheck{Command: "make check", Paths: "a.go"}}
	if same != copied {
		t.Fatal("equal briefs with a machine check must compare equal")
	}
	if same == other {
		t.Fatal("different machine checks must compare unequal")
	}
}
