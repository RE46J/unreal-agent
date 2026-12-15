package machinecheck

import (
	"path"
	"strings"
)

// Match reports whether name, relative to the work root, is one of the paths
// an allowed glob covers. Globs use "/" as the separator; a "**" level matches
// zero or more levels, every other level is a path.Match pattern, and a glob
// ending in "/" covers everything below it.
func Match(pattern, name string) bool {
	below := strings.HasSuffix(pattern, "/")
	pattern = path.Clean(pattern)
	if below {
		pattern += "/**"
	}
	name = path.Clean(name)
	return matchLevels(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func matchLevels(levels, names []string) bool {
	memo := make(map[[2]int]bool, len(levels)*len(names))
	known := make(map[[2]int]bool, len(levels)*len(names))
	var match func(level, name int) bool
	match = func(level, name int) bool {
		key := [2]int{level, name}
		if known[key] {
			return memo[key]
		}
		result := false
		switch {
		case level == len(levels):
			result = name == len(names)
		case levels[level] == "**":
			result = match(level+1, name) || (name < len(names) && match(level, name+1))
		case name == len(names):
			result = false
		default:
			ok, err := path.Match(levels[level], names[name])
			result = err == nil && ok && match(level+1, name+1)
		}
		known[key] = true
		memo[key] = result
		return result
	}
	return match(0, 0)
}

// withinPrefix turns a path relative to the work tree's top into one relative
// to the work root. A path outside the work root is not in scope and reports
// false.
func withinPrefix(prefix, name string) (string, bool) {
	if prefix == "" || prefix == "." {
		return name, true
	}
	rest, ok := strings.CutPrefix(name, prefix+"/")
	return rest, ok
}
