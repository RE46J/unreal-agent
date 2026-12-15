package permission

import (
	"path/filepath"
	"regexp"
	"strings"
)

// WorkspaceReadCommand reports whether command is one stage that only reads or
// searches files inside workspace, which the file tools do without a shell:
// cat, nl, head, sed -n 'N,Mp', grep, rg or find -name. A leading `cd DIR &&`
// is taken off first, one per repeat, and base is the directory the shell
// starts in (empty means workspace).
//
// Everything else is not one of these and belongs in the shell: a second
// command or a pipe, a redirection, an expansion or a glob the file tools
// cannot carry, an option they do not have, a path outside the workspace, or a
// cd that leaves it.
func WorkspaceReadCommand(command, workspace, base string) bool {
	if workspace == "" || command == "" {
		return false
	}
	if base == "" {
		base = workspace
	}
	rest, dir, ok := stripWorkspaceCDs(command, workspace, base)
	if !ok {
		return false
	}
	if redirectsOutput(rest) {
		return false
	}
	commands, ok := plainCommands(rest)
	if !ok || len(commands) != 1 {
		return false
	}
	words := commands[0]
	if words[0].glob || strings.Contains(words[0].text, "=") {
		return false // an expanded name, or an environment assignment
	}
	args := make([]string, 0, len(words)-1)
	for _, word := range words[1:] {
		if word.glob {
			return false // an unquoted * ? [ the shell would expand
		}
		args = append(args, word.text)
	}
	return readsFiles(words[0].text, args, workspace, dir)
}

// stripWorkspaceCDs takes the leading `cd DIR &&` off command, one per repeat,
// and reports the directory the last one enters. A cd outside workspace, a cd
// without a following &&, or a cd whose words are not one literal directory is
// not one of these.
func stripWorkspaceCDs(command, workspace, base string) (rest, dir string, ok bool) {
	rest, dir = strings.TrimSpace(command), base
	for isCD(rest) {
		end := indexUnquoted(rest, "&&")
		if end < 0 {
			return "", "", false
		}
		cd, parsed := plainCommands(rest[:end])
		if !parsed || len(cd) != 1 || len(cd[0]) != 2 || cd[0][0].text != "cd" || cd[0][1].glob {
			return "", "", false
		}
		target := cd[0][1].text
		if target == "" || strings.HasPrefix(target, "-") || strings.HasPrefix(target, "~") {
			return "", "", false
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		dir = filepath.Clean(target)
		if !insideWorkspace(workspace, dir) {
			return "", "", false
		}
		rest = strings.TrimSpace(rest[end+len("&&"):])
	}
	return rest, dir, true
}

// isCD reports a command that starts with the word cd.
func isCD(command string) bool {
	return command == "cd" || strings.HasPrefix(command, "cd ") || strings.HasPrefix(command, "cd\t")
}

// indexUnquoted is the first offset of word outside quotes, or -1.
func indexUnquoted(command, word string) int {
	quote := rune(0)
	for i, r := range command {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote = r
		case strings.HasPrefix(command[i:], word):
			return i
		}
	}
	return -1
}

// redirectsOutput reports an output redirection outside quotes, including the
// 2>/dev/null plainCommands drops.
func redirectsOutput(command string) bool {
	quote := rune(0)
	for _, r := range command {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote = r
		case r == '>':
			return true
		}
	}
	return false
}

var (
	positiveNumber = regexp.MustCompile(`^[0-9]+$`)
	headCount      = regexp.MustCompile(`^-[0-9]+$`)
	sedPrintList   = regexp.MustCompile(`^[0-9]+(,[0-9]+)?p(; *[0-9]+(,[0-9]+)?p)*$`)
)

// readsFiles reports whether the program and its arguments read or search the
// files of workspace from dir.
func readsFiles(program string, args []string, workspace, dir string) bool {
	switch program {
	case "cat":
		paths := operands(args, "-n")
		return paths != nil && pathsInside(workspace, dir, paths)
	case "nl":
		// nl numbers one file at a time.
		paths := operands(args, "-ba")
		return len(paths) == 1 && pathsInside(workspace, dir, paths)
	case "head":
		paths, ok := headOperands(args)
		return ok && pathsInside(workspace, dir, paths)
	case "sed":
		return len(args) == 3 && args[0] == "-n" && sedPrintList.MatchString(args[1]) && pathsInside(workspace, dir, args[2:])
	case "grep":
		return grepOperands(args, workspace, dir, grepOptions, false)
	case "rg":
		return grepOperands(args, workspace, dir, rgOptions, true)
	case "find":
		paths, ok := findOperands(args)
		return ok && pathsInside(workspace, dir, paths)
	}
	return false
}

// operands is the path operands of a program that takes only the given flag,
// or nil when an option is one it lacks or no path is left.
func operands(args []string, flag string) []string {
	paths := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == flag {
			continue
		}
		if strings.HasPrefix(arg, "-") {
			return nil
		}
		paths = append(paths, arg)
	}
	if len(paths) == 0 {
		return nil
	}
	return paths
}

// headOperands is head's paths for `-n N` and `-N`, which take no other option.
func headOperands(args []string) ([]string, bool) {
	var paths []string
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "-n":
			if i+1 >= len(args) || !positiveNumber.MatchString(args[i+1]) {
				return nil, false
			}
			i++
		case headCount.MatchString(arg):
		case strings.HasPrefix(arg, "-"):
			return nil, false
		default:
			paths = append(paths, arg)
		}
	}
	return paths, len(paths) > 0
}

// The options the file tools have: grep -rn -RIn -A3 and rg -n -F, without
// -c, -l, -L, -o, -v, -q, -w, -x, -m, -P, -e or a long option.
var (
	grepOptions = map[byte]bool{'n': true, 'i': true, 'E': true, 'F': true, 'I': true, 'H': true, 's': true, 'r': true, 'R': true}
	rgOptions   = map[byte]bool{'n': true, 'i': true, 'F': true}
)

// grepOperands reports grep's or rg's search: the first operand is the pattern
// and the rest are paths, or the current folder when there is no path and the
// search is recursive, which rg always is.
func grepOperands(args []string, workspace, dir string, options map[byte]bool, recursiveByDefault bool) bool {
	var seen []string
	recursive := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return false
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			seen = append(seen, arg)
			continue
		}
		letters := arg[1:]
		for j := 0; j < len(letters); j++ {
			switch letter := letters[j]; {
			case letter == 'r' || letter == 'R':
				if !options[letter] {
					return false
				}
				recursive = true
			case letter == 'A' || letter == 'B' || letter == 'C':
				// The count is the rest of this word (-A3) or the next word.
				if rest := letters[j+1:]; rest != "" {
					if !positiveNumber.MatchString(rest) {
						return false
					}
				} else if i+1 < len(args) && positiveNumber.MatchString(args[i+1]) {
					i++
				} else {
					return false
				}
				j = len(letters)
			case options[letter]:
			default:
				return false
			}
		}
	}
	if len(seen) == 0 {
		return false // no pattern
	}
	if len(seen) == 1 {
		// The pattern alone searches the current folder, which grep asks for
		// with -r and rg does by itself.
		return (recursive || recursiveByDefault) && insideWorkspace(workspace, dir)
	}
	return pathsInside(workspace, dir, seen[1:])
}

// findOperands reports find's one path for the options the file tools replace:
// -maxdepth N, -type f, -name P, -path P and -print, with a name or a path.
func findOperands(args []string) ([]string, bool) {
	var paths []string
	named := false
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; arg {
		case "-maxdepth":
			if i+1 >= len(args) || !positiveNumber.MatchString(args[i+1]) {
				return nil, false
			}
			i++
		case "-type":
			if i+1 >= len(args) || args[i+1] != "f" {
				return nil, false
			}
			i++
		case "-name", "-path":
			if i+1 >= len(args) {
				return nil, false
			}
			i++
			named = true
		case "-print":
		default:
			if strings.HasPrefix(arg, "-") || len(paths) > 0 {
				return nil, false
			}
			paths = append(paths, arg)
		}
	}
	return paths, named
}

// pathsInside reports paths that all name a file or folder in workspace, each
// relative to dir when it is relative. No path means dir itself.
func pathsInside(workspace, dir string, paths []string) bool {
	if !insideWorkspace(workspace, dir) {
		return false
	}
	for _, path := range paths {
		if path == "" || strings.HasPrefix(path, "~") {
			return false
		}
		full := path
		if !filepath.IsAbs(full) {
			full = filepath.Join(dir, full)
		}
		if !insideWorkspace(workspace, filepath.Clean(full)) {
			return false
		}
	}
	return true
}

// insideWorkspace reports a path at or below workspace once .. is resolved.
// Both sides are resolved through symlinks when they can be, and compared as
// written when they cannot.
func insideWorkspace(workspace, path string) bool {
	root, target := filepath.Clean(workspace), filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		target = resolved
	}
	relative, err := filepath.Rel(root, target)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// The sentence a route returns instead of running a command the file tools
// answer. The middle names the tools, which each route spells its own way.
const (
	workspaceReadPrefix = "Bash was not run: this command only reads or searches files in the workspace. "
	workspaceReadSuffix = " Use Bash for git, builds, tests and scripts, and for paths outside the workspace."
)

// WorkspaceReadMessage is that sentence with tools naming the route's own read,
// search and list tools.
func WorkspaceReadMessage(tools string) string {
	return workspaceReadPrefix + tools + workspaceReadSuffix
}
