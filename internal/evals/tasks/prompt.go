package tasks

import (
	"fmt"
	"strings"

	"github.com/flightway01/songbird/internal/evals/lang"
)

// System is the system prompt for every task.
const System = "You are a careful software engineer working in a real repository. " +
	"Answer exactly in the format asked for, with no extra commentary."

// Context limits for what a model is shown of a file.
const (
	wholeFileLines = 300
	windowLines    = 120
	headerLines    = 40
)

// excerpt returns the whole file when it is short, otherwise its header
// (package clause and imports) and a window around the line holding mark.
func excerpt(src, mark string) string {
	lines := strings.Split(src, "\n")
	if len(lines) <= wholeFileLines {
		return src
	}
	at := 0
	for i, l := range lines {
		if strings.Contains(l, mark) {
			at = i
			break
		}
	}
	lo, hi := max(0, at-windowLines), min(len(lines), at+windowLines)
	var b strings.Builder
	if lo > headerLines {
		b.WriteString(strings.Join(lines[:headerLines], "\n"))
		b.WriteString("\n\n// ... (lines omitted) ...\n\n")
	} else {
		lo = 0
	}
	b.WriteString(strings.Join(lines[lo:hi], "\n"))
	if hi < len(lines) {
		b.WriteString("\n\n// ... (rest of file omitted) ...\n")
	}
	return b.String()
}

func buildPrompt(a lang.Adapter, u lang.Unit, blank string) string {
	return fmt.Sprintf("Repository file `%s`. The body of `%s` has been removed (marked with a TODO comment). "+
		"Write the complete function `%s`, signature and body, so that the repository's tests pass. "+
		"Use only what this file and its package or module already provide; do not add dependencies.\n\n"+
		"Reply with exactly one ```%s code block holding the complete function.\n\n```%s\n%s\n```\n",
		u.File, u.Name, u.Name, a.Fence(), a.Fence(), excerpt(blank, "TODO: body removed"))
}

func verifyPrompt(a lang.Adapter, u lang.Unit, mutated, mark string) string {
	return fmt.Sprintf("Repository file `%s`. Exactly one small defect has been introduced into the function `%s`; "+
		"the repository's tests now fail because of it. Find it and fix it, changing nothing else.\n\n"+
		"Reply with exactly one ```%s code block holding the complete corrected function `%s`.\n\n```%s\n%s\n```\n",
		u.File, u.Name, a.Fence(), u.Name, a.Fence(), excerpt(mutated, mark))
}

func researchPrompt(fence, question string, context []string, choices []string) string {
	var b strings.Builder
	b.WriteString(question)
	b.WriteString("\n\n")
	for _, c := range context {
		fmt.Fprintf(&b, "```%s\n%s\n```\n\n", fence, c)
	}
	b.WriteString("Options:\n")
	for i, c := range choices {
		fmt.Fprintf(&b, "%c) %s\n", 'A'+i, c)
	}
	b.WriteString("\nReply with one line of the form `ANSWER: X`, where X is the letter of the single correct option.\n")
	return b.String()
}
