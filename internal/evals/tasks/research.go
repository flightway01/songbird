package tasks

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"

	"github.com/flightway01/songbird/internal/evals/lang"
)

// question is one research question before it becomes a Task.
type question struct {
	kind    string // caller, callee, implements
	key     string // what makes it unique, for the task id
	text    string
	context []string
	choices []string
	answer  int
}

const sourceCap = 60 // lines of a function shown as context

func capLines(s string, n int) (string, bool) {
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s, true
	}
	return strings.Join(lines[:n], "\n") + "\n// ... (truncated)", false
}

func label(f lang.Func) string { return fmt.Sprintf("`%s` in %s", f.Name, f.File) }

// research builds up to limit questions from the index. Every answer is
// computed from the syntax tree, and every question is checked to have
// exactly one option that satisfies it.
func research(idx lang.Index, rng *rand.Rand, limit int, keep func(file string) bool) ([]question, int) {
	count := map[string]int{}
	for _, f := range idx.Funcs {
		count[f.Ident]++
	}
	var funcs []lang.Func
	for _, f := range idx.Funcs {
		if count[f.Ident] == 1 && keep(f.File) && len(f.Ident) > 2 {
			funcs = append(funcs, f)
		}
	}
	calls := func(f lang.Func, ident string) bool { return slices.Contains(f.Calls, ident) }
	mentions := func(f lang.Func, ident string) bool { return strings.Contains(f.Source, ident) }
	pickOthers := func(n int, ok func(lang.Func) bool, near string) []lang.Func {
		var same, other []lang.Func
		for _, f := range funcs {
			if !ok(f) {
				continue
			}
			if dirOf(f.File) == dirOf(near) {
				same = append(same, f)
			} else {
				other = append(other, f)
			}
		}
		rng.Shuffle(len(same), func(i, j int) { same[i], same[j] = same[j], same[i] })
		rng.Shuffle(len(other), func(i, j int) { other[i], other[j] = other[j], other[i] })
		all := append(same, other...)
		if len(all) < n {
			return nil
		}
		return all[:n]
	}
	assemble := func(correct string, wrong []string) ([]string, int) {
		choices := append([]string{correct}, wrong...)
		rng.Shuffle(len(choices), func(i, j int) { choices[i], choices[j] = choices[j], choices[i] })
		return choices, slices.Index(choices, correct)
	}

	var caller, callee, impl []question
	rejected := 0
	// Which of these calls X?
	for _, x := range funcs {
		var callers []lang.Func
		for _, f := range funcs {
			if f.Ident != x.Ident && calls(f, x.Ident) {
				if shown, whole := capLines(f.Source, sourceCap); whole && strings.Contains(shown, x.Ident+"(") {
					callers = append(callers, f)
				}
			}
		}
		if len(callers) == 0 {
			continue
		}
		c := callers[rng.IntN(len(callers))]
		wrong := pickOthers(3, func(f lang.Func) bool {
			_, whole := capLines(f.Source, sourceCap)
			return f.Ident != x.Ident && f.Ident != c.Ident && !mentions(f, x.Ident+"(") && whole
		}, c.File)
		if wrong == nil {
			rejected++
			continue
		}
		opts := append([]lang.Func{c}, wrong...)
		rng.Shuffle(len(opts), func(i, j int) { opts[i], opts[j] = opts[j], opts[i] })
		var ctx, choices []string
		answer := -1
		for i, o := range opts {
			ctx = append(ctx, o.Source)
			choices = append(choices, label(o))
			if o.Ident == c.Ident {
				answer = i
			}
		}
		if n := countTrue(opts, func(f lang.Func) bool { return calls(f, x.Ident) }); n != 1 {
			rejected++
			continue
		}
		caller = append(caller, question{kind: "caller", key: "caller:" + x.Ident + ":" + c.Ident,
			text:    fmt.Sprintf("Here are four functions from the repository. Which one calls `%s` (defined in %s)?", x.Ident, x.File),
			context: ctx, choices: choices, answer: answer})
	}
	// Which of these does F call?
	for _, f := range funcs {
		var callees []lang.Func
		for _, g := range funcs {
			if g.Ident != f.Ident && calls(f, g.Ident) {
				callees = append(callees, g)
			}
		}
		shown, whole := capLines(f.Source, sourceCap)
		if len(callees) == 0 || !whole {
			continue
		}
		c := callees[rng.IntN(len(callees))]
		wrong := pickOthers(3, func(g lang.Func) bool {
			return g.Ident != f.Ident && !strings.Contains(f.Source, g.Ident)
		}, c.File)
		if wrong == nil {
			rejected++
			continue
		}
		var names []string
		for _, w := range wrong {
			names = append(names, label(w))
		}
		choices, answer := assemble(label(c), names)
		callee = append(callee, question{kind: "callee", key: "callee:" + f.Ident + ":" + c.Ident,
			text:    fmt.Sprintf("Here is `%s` from %s. Which of the listed repository functions does it call directly?", f.Name, f.File),
			context: []string{shown}, choices: choices, answer: answer})
	}
	// Which of these types implements interface I (by method names)?
	for _, it := range idx.Ifaces {
		if !keep(it.File) {
			continue
		}
		var yes, no []lang.Type
		for _, t := range idx.Types {
			if !keep(t.File) {
				continue
			}
			if hasAll(t.Methods, it.Methods) {
				yes = append(yes, t)
			} else if shares(t.Methods, it.Methods) || len(t.Methods) > 0 {
				no = append(no, t)
			}
		}
		if len(yes) == 0 || len(no) < 3 {
			continue
		}
		c := yes[rng.IntN(len(yes))]
		// Distractors sharing a method name are the plausible ones.
		slices.SortStableFunc(no, func(a, b lang.Type) int {
			return boolInt(!shares(a.Methods, it.Methods)) - boolInt(!shares(b.Methods, it.Methods))
		})
		var wrong []lang.Type
		for _, t := range no {
			if t.Name != c.Name && !slices.ContainsFunc(wrong, func(w lang.Type) bool { return w.Name == t.Name }) {
				wrong = append(wrong, t)
			}
			if len(wrong) == 3 {
				break
			}
		}
		if len(wrong) < 3 {
			rejected++
			continue
		}
		opts := append([]lang.Type{c}, wrong...)
		rng.Shuffle(len(opts), func(i, j int) { opts[i], opts[j] = opts[j], opts[i] })
		ctx := []string{it.Source}
		var choices []string
		answer := -1
		for i, o := range opts {
			choices = append(choices, fmt.Sprintf("`%s` in %s", o.Name, o.File))
			ctx = append(ctx, "// methods of "+o.Name+"\n"+strings.Join(o.Sigs, "\n"))
			if o.Name == c.Name && o.File == c.File {
				answer = i
			}
		}
		impl = append(impl, question{kind: "implements", key: "implements:" + it.File + ":" + it.Name + ":" + c.File + ":" + c.Name,
			text:    fmt.Sprintf("Here is the interface `%s` from %s, followed by the methods of four types. Which type has every method the interface names?", it.Name, it.File),
			context: ctx, choices: choices, answer: answer})
	}
	for _, qs := range [][]question{caller, callee, impl} {
		rng.Shuffle(len(qs), func(i, j int) { qs[i], qs[j] = qs[j], qs[i] })
	}
	// Interleave the three kinds so a cap keeps a mix.
	var out []question
	for i := 0; len(out) < limit; i++ {
		added := false
		for _, qs := range [][]question{caller, callee, impl} {
			if i < len(qs) && len(out) < limit {
				out = append(out, qs[i])
				added = true
			}
		}
		if !added {
			break
		}
	}
	return out, rejected
}

func countTrue[T any](xs []T, f func(T) bool) int {
	n := 0
	for _, x := range xs {
		if f(x) {
			n++
		}
	}
	return n
}

func hasAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

func shares(have, want []string) bool {
	for _, w := range want {
		if slices.Contains(have, w) {
			return true
		}
	}
	return false
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func dirOf(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i]
	}
	return "."
}
