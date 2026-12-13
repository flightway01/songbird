package model

import (
	"regexp"
	"strings"
)

var (
	thinkRe = regexp.MustCompile(`(?s)<think>.*?</think>`)
	fenceRe = regexp.MustCompile("(?s)```[ \t]*([A-Za-z0-9_+-]*)[^\n]*\n(.*?)(?:```|$)")
)

// StripThink removes reasoning sections. An unclosed <think> drops
// everything after it; a stray </think> drops everything before it.
func StripThink(s string) string {
	s = thinkRe.ReplaceAllString(s, "")
	if i := strings.LastIndex(s, "</think>"); i >= 0 {
		s = s[i+len("</think>"):]
	}
	if i := strings.Index(s, "<think>"); i >= 0 {
		s = s[:i]
	}
	return s
}

// ExtractCode pulls code out of a reply: the fenced block that mentions
// ident (the largest one otherwise), or, without fences, the reply from the
// first line that starts a declaration. ok is false when nothing that looks
// like code is left.
func ExtractCode(reply, ident string) (string, bool) {
	s := strings.TrimSpace(StripThink(reply))
	if s == "" {
		return "", false
	}
	var blocks []string
	for _, m := range fenceRe.FindAllStringSubmatch(s, -1) {
		if b := strings.TrimSpace(m[2]); b != "" {
			blocks = append(blocks, b)
		}
	}
	if len(blocks) > 0 {
		best, bestHas := "", false
		for _, b := range blocks {
			has := ident != "" && strings.Contains(b, ident)
			if (has && !bestHas) || (has == bestHas && len(b) > len(best)) {
				best, bestHas = b, has
			}
		}
		return best, true
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		t := strings.TrimSpace(l)
		for _, p := range []string{"func ", "function ", "async function ", "export ", "const ", "import ", "package "} {
			if strings.HasPrefix(t, p) {
				return strings.TrimSpace(strings.Join(lines[i:], "\n")), true
			}
		}
	}
	// Prose only: nothing we can call code.
	if !strings.ContainsAny(s, "{};") {
		return "", false
	}
	return s, true
}

var (
	answerRe = regexp.MustCompile(`(?i)answer(?:\s+is)?\W{0,6}\(?\b([A-H])\b`)
	soloRe   = regexp.MustCompile(`(?m)^\W{0,3}\(?([A-H])\)?\W{0,3}$`)
	leadRe   = regexp.MustCompile(`(?m)^\W{0,3}\(?([A-H])[).:]`)
)

// ExtractChoice finds the letter a reply chose among n options, or "".
func ExtractChoice(reply string, n int) string {
	s := strings.TrimSpace(StripThink(reply))
	valid := func(l string) bool { return l != "" && int(strings.ToUpper(l)[0]-'A') < n }
	for _, re := range []*regexp.Regexp{answerRe, soloRe, leadRe} {
		ms := re.FindAllStringSubmatch(s, -1)
		if len(ms) == 0 {
			continue
		}
		// The last "ANSWER:" wins: models restate options before answering.
		l := strings.ToUpper(ms[len(ms)-1][1])
		if re != answerRe {
			l = strings.ToUpper(ms[0][1])
		}
		if valid(l) {
			return l
		}
	}
	return ""
}
