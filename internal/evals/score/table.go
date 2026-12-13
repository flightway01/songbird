package score

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/flightway01/songbird/internal/evals/config"
	"github.com/flightway01/songbird/internal/evals/tasks"
)

// Table is the gateway's routing table, schema version 2
// (internal/routing.ParseTable reads it).
type Table struct {
	Version   int         `json:"version"`
	Generated time.Time   `json:"generated"`
	Source    string      `json:"source"`
	Cells     []TableCell `json:"cells"`
}

// TableCell is one repo × kind decision.
type TableCell struct {
	Repo     string `json:"repo"`
	Task     string `json:"task"`
	Target   Target `json:"target"`
	Evidence string `json:"evidence"`
}

// Target names a gateway backend and one of its models.
type Target struct {
	Backend string `json:"backend"`
	Model   string `json:"model"`
}

// Decision explains one cell, for people.
type Decision struct {
	TableCell
	Model string // the chosen eval model, or "" for the frontier
}

// TooFew says plainly that a cell ran fewer tasks than the bar needs.
func TooFew(run, need int) string {
	return fmt.Sprintf("%d tasks, the bar needs %d", run, need)
}

// pctBelow writes x, which is below bar, as a percentage with enough
// digits that it does not round up to the bar ("59.6%", not "60%").
func pctBelow(x, bar float64) string {
	for _, f := range []string{"%.0f%%", "%.1f%%", "%.2f%%"} {
		if s := fmt.Sprintf(f, 100*x); s != fmt.Sprintf(f, 100*bar) {
			return s
		}
	}
	return fmt.Sprintf("%.3f%%", 100*x)
}

// Check says whether a cell clears every bar, and if not, why not.
func Check(c Cell, cfg *config.Config) (ok bool, why []string) {
	b := cfg.Bars
	budget := cfg.TimeBudget[c.Kind].D()
	if c.Passed == 0 {
		why = append(why, "passed none")
	}
	if c.Run < b.MinTasks {
		why = append(why, fmt.Sprintf("%d %s-mode tasks, the bar needs %d", c.Run, c.Mode, b.MinTasks))
	}
	if c.Rate < b.PassRate {
		why = append(why, fmt.Sprintf("pass rate %s below %.0f%%", pctBelow(c.Rate, b.PassRate), 100*b.PassRate))
	}
	if c.Low < b.LowerBound {
		why = append(why, fmt.Sprintf("interval low end %s below %.0f%%", pctBelow(c.Low, b.LowerBound), 100*b.LowerBound))
	}
	if c.Median > budget {
		why = append(why, fmt.Sprintf("median %s over the %s budget", secs(c.Median), secs(budget)))
	}
	return len(why) == 0, why
}

// Any is the wildcard in a version 2 row.
const Any = "*"

// CutOff explains a cell whose failures are mostly answers cut off by the
// output or context limit, or "" when they are not.
func CutOff(c Cell) string {
	fails := c.Run - c.Passed
	cut := c.Reasons["cut-off"]
	if fails == 0 || 2*cut <= fails {
		return ""
	}
	return fmt.Sprintf("%d of %d failures were cut off by the output limit; raise max_tokens or context before trusting this", cut, fails)
}

// verdict is one model's standing on one or more cells.
type verdict struct {
	model string
	pass  bool
	cells []Cell
	why   []string // why not, naming the kind when several kinds count
	score float64  // for "best": the mean pass rate
}

// judge checks a model's cells for the given kinds. Missing kinds fail.
func judge(cfg *config.Config, model string, kinds []string, get func(kind string) (Cell, bool), nameKind bool) verdict {
	v := verdict{model: model, pass: true}
	for _, k := range kinds {
		c, ok := get(k)
		prefix := ""
		if nameKind {
			prefix = k + ": "
		}
		if !ok {
			v.pass = false
			v.why = append(v.why, prefix+"not scored")
			continue
		}
		v.cells = append(v.cells, c)
		v.score += c.Rate / float64(len(kinds))
		if ok, why := Check(c, cfg); !ok || c.Passed == 0 {
			v.pass = false
			for _, w := range why {
				v.why = append(v.why, prefix+w)
			}
		}
	}
	return v
}

func describe(c Cell) string {
	return fmt.Sprintf("%d of %d %s tasks in %s mode (median %s, 95%% interval %.0f-%.0f%%)",
		c.Passed, c.Run, c.Kind, c.Mode, secs(c.Median), 100*c.Low, 100*c.High)
}

// decide picks the first local model, in preference order, that passes;
// otherwise the frontier target, naming the best local model and what held
// it back. scope is "" for one repo, or words such as "pooled across 2 repos".
//
// The cell is decided on one mode's results (bars.mode). When there are
// none, other says whether the other mode has results, so the evidence can
// say why they do not count.
func decide(cfg *config.Config, repo, task string, kinds []string, get func(model, kind string) (Cell, bool), scope string, other bool) Decision {
	d := Decision{TableCell: TableCell{Repo: repo, Task: task, Target: Target{cfg.Frontier.Backend, cfg.Frontier.Model}}}
	mode := cfg.Bars.Mode
	what := task + " tasks in " + mode + " mode"
	if task == Any {
		what = "every kind (" + strings.Join(kinds, ", ") + ") in " + mode + " mode"
	}
	if scope != "" {
		scope = ", " + scope
	}
	none := func() string {
		w := what
		if task == Any {
			w = "any kind in " + mode + " mode"
		}
		s := fmt.Sprintf("no local model was scored on %s%s; using the frontier model", w, scope)
		if other {
			s += fmt.Sprintf(" (there are %s results, but bars.mode is %s and the modes are never pooled)", otherMode(mode), mode)
		}
		return s
	}
	if len(kinds) == 0 {
		d.Evidence = none()
		return d
	}
	var best *verdict
	for _, m := range cfg.Models {
		if m.Where == "frontier" {
			continue
		}
		v := judge(cfg, m.Name, kinds, func(k string) (Cell, bool) { return get(m.Name, k) }, task == Any)
		if len(v.cells) == 0 {
			continue
		}
		if v.pass {
			d.Model = m.Name
			d.Target = Target{m.Target.Backend, m.Target.Model}
			var parts []string
			for _, c := range v.cells {
				parts = append(parts, describe(c))
			}
			d.Evidence = fmt.Sprintf("%s passed %s%s; bar %.0f%%", m.Name, strings.Join(parts, "; "), scope, 100*cfg.Bars.PassRate)
			return d
		}
		if best == nil || v.score > best.score {
			vv := v
			best = &vv
		}
	}
	if best == nil {
		d.Evidence = none()
		return d
	}
	if task == Any {
		held := best.why[0]
		kind, _, _ := strings.Cut(held, ":")
		d.Evidence = fmt.Sprintf("no local model met the bars in %s%s: best was %s, held back by %s tasks (%s); using the frontier model",
			what, scope, best.model, kind, strings.Join(best.why, "; "))
		return d
	}
	c := best.cells[0]
	why := best.why
	if note := CutOff(c); note != "" {
		why = append(why, note)
	}
	d.Evidence = fmt.Sprintf("no local model passed: best was %s at %d of %d %s tasks in %s mode%s (%s); using the frontier model",
		best.model, c.Passed, c.Run, task, mode, scope, strings.Join(why, "; "))
	return d
}

func otherMode(m string) string {
	if m == config.ModeLoop {
		return config.ModeOneshot
	}
	return config.ModeLoop
}

func pooled(n int) string {
	if n == 1 {
		return "pooled across 1 repo"
	}
	return fmt.Sprintf("pooled across %d repos", n)
}

// Build writes the routing table (version 2) from graded results: a row
// per repo and kind, then wildcard rows. (repo, "*") needs a model to meet
// the bars in every kind the repo was scored on; ("*", kind) pools tasks and
// passes across repos; ("*", "*") pools and needs every kind. A model that
// passed nothing is never chosen.
func Build(cfg *config.Config, rs []tasks.Result, now time.Time) (Table, []Decision) {
	// One mode decides; the other is only mentioned when it is all there is.
	otherRepo := map[string]bool{}
	var mine []tasks.Result
	for _, r := range rs {
		if tasks.ModeOf(r) == cfg.Bars.Mode {
			mine = append(mine, r)
		} else {
			otherRepo[r.Repo], otherRepo[Any] = true, true
		}
	}
	rs = mine
	var order []string
	for _, m := range cfg.Models {
		order = append(order, m.Name)
	}
	byKey := map[[3]string]Cell{}
	repoKinds := map[string][]string{}
	for _, c := range Cells(rs, order) {
		byKey[[3]string{c.Repo, c.Kind, c.Model}] = c
		if !slices.Contains(repoKinds[c.Repo], c.Kind) {
			repoKinds[c.Repo] = append(repoKinds[c.Repo], c.Kind)
		}
	}
	pooledRS := make([]tasks.Result, len(rs))
	reposByKind := map[string]map[string]bool{}
	for i, r := range rs {
		if reposByKind[r.Kind] == nil {
			reposByKind[r.Kind] = map[string]bool{}
		}
		reposByKind[r.Kind][r.Repo] = true
		r.Repo = Any
		pooledRS[i] = r
	}
	for _, c := range Cells(pooledRS, order) {
		byKey[[3]string{Any, c.Kind, c.Model}] = c
	}
	get := func(repo string) func(model, kind string) (Cell, bool) {
		return func(model, kind string) (Cell, bool) {
			c, ok := byKey[[3]string{repo, kind, model}]
			return c, ok
		}
	}
	inOrder := func(ks []string) []string {
		var out []string
		for _, k := range config.Kinds {
			if slices.Contains(ks, k) {
				out = append(out, k)
			}
		}
		return out
	}

	t := Table{Version: 2, Generated: now.UTC(), Source: "songbird eval table (tuning set, " + cfg.Bars.Mode + " mode)"}
	var ds []Decision
	add := func(d Decision) {
		t.Cells = append(t.Cells, d.TableCell)
		ds = append(ds, d)
	}
	for _, r := range cfg.Repos {
		for _, kind := range config.Kinds {
			var ks []string
			if slices.Contains(repoKinds[r.Name], kind) {
				ks = []string{kind}
			}
			add(decide(cfg, r.Name, kind, ks, get(r.Name), "", otherRepo[r.Name]))
		}
		add(decide(cfg, r.Name, Any, inOrder(repoKinds[r.Name]), get(r.Name), "", otherRepo[r.Name]))
	}
	var allKinds []string
	for _, kind := range config.Kinds {
		n := len(reposByKind[kind])
		var ks []string
		if n > 0 {
			ks = []string{kind}
			allKinds = append(allKinds, kind)
		}
		add(decide(cfg, Any, kind, ks, get(Any), pooled(n), otherRepo[Any]))
	}
	repos := map[string]bool{}
	for _, r := range rs {
		repos[r.Repo] = true
	}
	add(decide(cfg, Any, Any, allKinds, get(Any), pooled(len(repos)), otherRepo[Any]))
	return t, ds
}

// JSON encodes the table.
func (t Table) JSON() []byte {
	b, _ := json.MarshalIndent(t, "", "  ")
	return append(b, '\n')
}
