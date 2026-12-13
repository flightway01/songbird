package config

import (
	"strings"
	"unicode"
)

// IsModelPattern reports whether a match.model value is a pattern: it
// contains at least one '*'.
func IsModelPattern(s string) bool { return strings.Contains(s, "*") }

// MatchModel reports whether name matches pattern. '*' matches any run of
// characters, including none; every other character matches itself. The
// pattern is anchored to the whole name. A pattern without '*' is an exact
// comparison.
func MatchModel(pattern, name string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == name
	}
	first, last := parts[0], parts[len(parts)-1]
	if len(name) < len(first)+len(last) || !strings.HasPrefix(name, first) || !strings.HasSuffix(name, last) {
		return false
	}
	rest := name[len(first) : len(name)-len(last)]
	for _, p := range parts[1 : len(parts)-1] {
		i := strings.Index(rest, p)
		if i < 0 {
			return false
		}
		rest = rest[i+len(p):]
	}
	return true
}

// modelPatternProblem explains why a match.model value is not acceptable,
// or returns "" when it is.
func modelPatternProblem(s string) string {
	if len(s) > 256 {
		return "must be at most 256 characters"
	}
	for _, r := range s {
		if unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return "must not contain spaces or control characters"
		}
	}
	if !IsModelPattern(s) {
		return ""
	}
	if strings.Contains(s, "/") {
		return "a pattern must not contain '/': \"<backend>/<model>\" is the direct form, controlled by routing.allow_direct"
	}
	if strings.ContainsAny(s, "?[]\\") {
		return "only '*' is special in a pattern; '?', '[', ']' and '\\' are not allowed"
	}
	return ""
}
