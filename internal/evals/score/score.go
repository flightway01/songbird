// Package score turns graded results into per-cell scores and writes the
// gateway's routing table from them.
//
// The table names gateway targets (backend id and model). Those names must
// match the gateway's own config, and the gateway applies a cell only when
// its target is one the matched rule already allows: the table chooses among
// allowed targets, it never adds one.
package score

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/flightway01/songbird/internal/evals/config"
	"github.com/flightway01/songbird/internal/evals/tasks"
)

// Cell is one repo × kind × model.
type Cell struct {
	Repo, Kind, Model string
	Mode              string // oneshot or loop; never pooled
	Run, Passed       int
	Rate              float64
	Low, High         float64 // 95% Wilson interval
	Median, P90       time.Duration
	PromptTokens      int // totals
	CompletionTokens  int
	Reasons           map[string]int
	// Loop mode: median steps and tool calls by name over the cell.
	Steps int
	Tools map[string]int
}

// Wilson returns the 95% Wilson score interval for k successes in n trials.
func Wilson(k, n int) (lo, hi float64) {
	if n == 0 {
		return 0, 0
	}
	const z = 1.959963984540054
	p := float64(k) / float64(n)
	nf := float64(n)
	den := 1 + z*z/nf
	mid := (p + z*z/(2*nf)) / den
	half := z * math.Sqrt(p*(1-p)/nf+z*z/(4*nf*nf)) / den
	return math.Max(0, mid-half), math.Min(1, mid+half)
}

// Percentile returns the q-quantile (0..1) by nearest rank.
func Percentile(ds []time.Duration, q float64) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	i := int(math.Ceil(q*float64(len(s)))) - 1
	return s[min(max(i, 0), len(s)-1)]
}

// Latest keeps the most recent result per task and model, and only the
// given set ("" keeps all).
func Latest(rs []tasks.Result, set string) []tasks.Result {
	idx := map[[3]string]int{}
	var out []tasks.Result
	for _, r := range rs {
		if set != "" && r.Set != set {
			continue
		}
		k := [3]string{r.TaskID, r.Model, tasks.ModeOf(r)}
		if i, ok := idx[k]; ok {
			if r.Time.After(out[i].Time) {
				out[i] = r
			}
			continue
		}
		idx[k] = len(out)
		out = append(out, r)
	}
	return out
}

// Cells aggregates results into cells, sorted by repo, kind, model order.
// Results whose call never produced an answer for reasons on our side
// ("error") still count as run: they are failures the router must see.
func Cells(rs []tasks.Result, modelOrder []string) []Cell {
	m := map[[4]string]*Cell{}
	times := map[[4]string][]time.Duration{}
	steps := map[[4]string][]time.Duration{}
	for _, r := range rs {
		mode := tasks.ModeOf(r)
		k := [4]string{r.Repo, r.Kind, r.Model, mode}
		c := m[k]
		if c == nil {
			c = &Cell{Repo: r.Repo, Kind: r.Kind, Model: r.Model, Mode: mode, Reasons: map[string]int{}}
			m[k] = c
		}
		if mode == config.ModeLoop {
			steps[k] = append(steps[k], time.Duration(r.Steps))
			for name, n := range r.Tools {
				if c.Tools == nil {
					c.Tools = map[string]int{}
				}
				c.Tools[name] += n
			}
		}
		c.Run++
		if r.Passed {
			c.Passed++
		}
		c.Reasons[r.Reason]++
		c.PromptTokens += r.PromptTokens
		c.CompletionTokens += r.CompletionTokens
		took := r.ModelMs
		if mode == config.ModeLoop {
			took = r.LoopMs // what a coding tool waits for: model and tools
		}
		times[k] = append(times[k], time.Duration(took)*time.Millisecond)
	}
	out := make([]Cell, 0, len(m))
	for k, c := range m {
		c.Rate = float64(c.Passed) / float64(c.Run)
		c.Low, c.High = Wilson(c.Passed, c.Run)
		c.Median = Percentile(times[k], 0.5)
		c.P90 = Percentile(times[k], 0.9)
		if len(steps[k]) > 0 {
			c.Steps = int(Percentile(steps[k], 0.5))
		}
		out = append(out, *c)
	}
	rank := func(name string) int {
		if i := slices.Index(modelOrder, name); i >= 0 {
			return i
		}
		return len(modelOrder)
	}
	kindRank := func(k string) int { return slices.Index([]string{"build", "verify", "research"}, k) }
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Repo != b.Repo {
			return a.Repo < b.Repo
		}
		if a.Kind != b.Kind {
			return kindRank(a.Kind) < kindRank(b.Kind)
		}
		if rank(a.Model) != rank(b.Model) {
			return rank(a.Model) < rank(b.Model)
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		return a.Mode > b.Mode // oneshot before loop
	})
	return out
}

// Render formats cells as a plain-text table. A cell with fewer than
// minTasks tasks says so; 0 turns the note off.
func Render(cells []Cell, minTasks int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%-12s %-9s %-10s %-7s %5s %6s %6s  %-13s %8s %8s %9s  %s\n",
		"repo", "kind", "model", "mode", "run", "passed", "rate", "95% interval", "median", "p90", "tokens", "failures")
	for _, c := range cells {
		var fails []string
		keys := make([]string, 0, len(c.Reasons))
		for k := range c.Reasons {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if k != "passed" {
				fails = append(fails, fmt.Sprintf("%s %d", k, c.Reasons[k]))
			}
		}
		fmt.Fprintf(&b, "%-12s %-9s %-10s %-7s %5d %6d %5.0f%%  %4.0f%% - %3.0f%% %8s %8s %9d  %s\n",
			c.Repo, c.Kind, c.Model, c.Mode, c.Run, c.Passed, 100*c.Rate, 100*c.Low, 100*c.High,
			secs(c.Median), secs(c.P90), c.PromptTokens+c.CompletionTokens, strings.Join(fails, ", "))
		if c.Mode == config.ModeLoop {
			names := make([]string, 0, len(c.Tools))
			for n := range c.Tools {
				names = append(names, n)
			}
			sort.Strings(names)
			var calls []string
			for _, n := range names {
				calls = append(calls, fmt.Sprintf("%s %d", n, c.Tools[n]))
			}
			if len(calls) == 0 {
				calls = []string{"none"}
			}
			fmt.Fprintf(&b, "    loop: median %d steps; tool calls: %s\n", c.Steps, strings.Join(calls, ", "))
		}
		if c.Run < minTasks {
			b.WriteString("    too few to decide: " + TooFew(c.Run, minTasks) + "\n")
		}
	}
	return b.String()
}

func secs(d time.Duration) string {
	if d < 10*time.Second {
		return fmt.Sprintf("%.1f s", d.Seconds())
	}
	return fmt.Sprintf("%.0f s", d.Seconds())
}
