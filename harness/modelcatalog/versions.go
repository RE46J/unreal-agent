package modelcatalog

import (
	"strconv"
	"strings"
)

// ParseModelVersion reads the tier and version from a model ID following
// DESIGN section 1 of Job 4: the ID is lowercased and split on "-"; a
// version word matches ^[a-z]*\d{1,3}(\.\d{1,3})*$ with letters allowed only
// before the digits, a date word is digits only with 4 or more digits, and
// everything else is an ordinary word. A version run is a maximal sequence
// of version words in which the second and later words have no letters
// (claude-opus-4-5 is the single version 4.5). A date word, and the
// digits-only words right after it, belong to neither the version nor the
// tier (claude-haiku-4-5-20251001 is tier claude-haiku-* version 4.5). The
// tier replaces the version run with the run's first word letters plus "*"
// (kimi-k2.7-code -> kimi-k*-code). An ID is readable only when it has
// exactly one version run; zero or two or more runs yield ok == false.
func ParseModelVersion(id string) (tier string, version []int, ok bool) {
	tokens := strings.Split(strings.ToLower(id), "-")
	filtered := make([]string, 0, len(tokens))
	for i := 0; i < len(tokens); i++ {
		if isModelVersionDateWord(tokens[i]) {
			for i+1 < len(tokens) && isModelVersionDigitsOnly(tokens[i+1]) {
				i++
			}
			continue
		}
		filtered = append(filtered, tokens[i])
	}
	type versionRun struct {
		start, end int
		prefix     string
		version    []int
	}
	var runs []versionRun
	for i := 0; i < len(filtered); {
		first, readable := parseModelVersionWord(filtered[i])
		if !readable {
			i++
			continue
		}
		version := append([]int(nil), first.nums...)
		j := i + 1
		for j < len(filtered) {
			next, nextReadable := parseModelVersionWord(filtered[j])
			if !nextReadable || next.prefix != "" {
				break
			}
			version = append(version, next.nums...)
			j++
		}
		runs = append(runs, versionRun{start: i, end: j, prefix: first.prefix, version: version})
		i = j
	}
	if len(runs) != 1 {
		return "", nil, false
	}
	run := runs[0]
	parts := make([]string, 0, len(filtered))
	parts = append(parts, filtered[:run.start]...)
	parts = append(parts, run.prefix+"*")
	parts = append(parts, filtered[run.end:]...)
	return strings.Join(parts, "-"), run.version, true
}

type modelVersionWord struct {
	prefix string
	nums   []int
}

func parseModelVersionWord(token string) (modelVersionWord, bool) {
	i := 0
	for i < len(token) && token[i] >= 'a' && token[i] <= 'z' {
		i++
	}
	rest := token[i:]
	if rest == "" || rest[0] < '0' || rest[0] > '9' {
		return modelVersionWord{}, false
	}
	var nums []int
	for _, part := range strings.Split(rest, ".") {
		if len(part) == 0 || len(part) > 3 || !isModelVersionDigitsOnly(part) {
			return modelVersionWord{}, false
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return modelVersionWord{}, false
		}
		nums = append(nums, n)
	}
	return modelVersionWord{prefix: token[:i], nums: nums}, true
}

func isModelVersionDigitsOnly(token string) bool {
	if token == "" {
		return false
	}
	for i := 0; i < len(token); i++ {
		if token[i] < '0' || token[i] > '9' {
			return false
		}
	}
	return true
}

func isModelVersionDateWord(token string) bool {
	return len(token) >= 4 && isModelVersionDigitsOnly(token)
}

// CompareModelVersions compares two versions element by element, treating
// missing elements as 0 (6 equals 6.0 and is below 6.2), and returns -1, 0,
// or 1.
func CompareModelVersions(a, b []int) int {
	length := max(len(a), len(b))
	for i := range length {
		av, bv := 0, 0
		if i < len(a) {
			av = a[i]
		}
		if i < len(b) {
			bv = b[i]
		}
		switch {
		case av < bv:
			return -1
		case av > bv:
			return 1
		}
	}
	return 0
}

// SupersededModels reports, per tier within this one catalog, every readable
// model whose version is below the tier's newest version, mapped to its
// replacement: the first readable model in catalog order at the newest
// version, or, when there is none, the first alias at the newest version.
// A model whose own ID is unreadable but whose ResolvedModel is readable
// (an alias such as opus) counts toward its resolved tier and version but
// is itself never superseded. Models readable neither way never appear.
// It returns nil when the catalog is unavailable or nothing is superseded.
func SupersededModels(c Catalog) map[string]string {
	if !c.Available {
		return nil
	}
	type tierEntry struct {
		id        string
		version   []int
		parseable bool
		alias     bool
	}
	byTier := map[string][]tierEntry{}
	for _, m := range c.Models {
		if tier, version, ok := ParseModelVersion(m.ID); ok {
			byTier[tier] = append(byTier[tier], tierEntry{id: m.ID, version: version, parseable: true})
			continue
		}
		if m.ResolvedModel == "" {
			continue
		}
		if tier, version, ok := ParseModelVersion(m.ResolvedModel); ok {
			byTier[tier] = append(byTier[tier], tierEntry{id: m.ID, version: version, alias: true})
		}
	}
	var superseded map[string]string
	for _, entries := range byTier {
		var newest []int
		for i, entry := range entries {
			if i == 0 || CompareModelVersions(entry.version, newest) > 0 {
				newest = entry.version
			}
		}
		target := ""
		for _, entry := range entries {
			if entry.parseable && CompareModelVersions(entry.version, newest) == 0 {
				target = entry.id
				break
			}
		}
		if target == "" {
			for _, entry := range entries {
				if entry.alias && CompareModelVersions(entry.version, newest) == 0 {
					target = entry.id
					break
				}
			}
		}
		for _, entry := range entries {
			if entry.alias || CompareModelVersions(entry.version, newest) >= 0 {
				continue
			}
			if superseded == nil {
				superseded = map[string]string{}
			}
			superseded[entry.id] = target
		}
	}
	return superseded
}

// ApplyModelVersions records SupersededModels in the returned catalog copy.
// With all == false the superseded models are removed from Models, so Find
// and FindSelection no longer locate them; with all == true they stay. An
// unavailable catalog is returned unchanged (as a copy). The input catalog
// is never modified.
func ApplyModelVersions(c Catalog, all bool) Catalog {
	out := c.Clone()
	if !c.Available {
		return out
	}
	superseded := SupersededModels(c)
	out.Superseded = superseded
	if all || len(superseded) == 0 {
		return out
	}
	models := make([]Model, 0, len(out.Models))
	for _, m := range out.Models {
		if _, gone := superseded[m.ID]; !gone {
			models = append(models, m)
		}
	}
	out.Models = models
	return out
}
