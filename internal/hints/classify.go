package hints

import (
	"slices"
	"strings"

	"github.com/flightway01/songbird/internal/config"
)

// Classify returns the task kind and rule name of the first classify rule
// that request matches, or "", "" when none does.
func Classify(rules []config.ClassifyRule, f *Facts, model, userAgent string) (task, rule string) {
	for _, r := range rules {
		if classifyMatch(r.Match, f, model, userAgent) {
			return r.Task, r.Name
		}
	}
	return "", ""
}

func classifyMatch(m config.ClassifyMatch, f *Facts, model, userAgent string) bool {
	if m.Model != "" && !config.MatchModel(m.Model, model) {
		return false
	}
	if m.UserAgent != "" && !config.MatchModel(m.UserAgent, userAgent) {
		return false
	}
	if m.HasTools != nil && *m.HasTools != f.HasTools() {
		return false
	}
	if len(m.ToolsAny) > 0 && !slices.ContainsFunc(m.ToolsAny, func(t string) bool { return slices.Contains(f.Tools, t) }) {
		return false
	}
	for _, t := range m.ToolsAll {
		if !slices.Contains(f.Tools, t) {
			return false
		}
	}
	for _, t := range m.ToolsNone {
		if slices.Contains(f.Tools, t) {
			return false
		}
	}
	if len(m.SystemContains) > 0 && !slices.ContainsFunc(m.SystemContains, func(s string) bool { return strings.Contains(f.System, s) }) {
		return false
	}
	return true
}
