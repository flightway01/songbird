// Package compare scores the held-back comparison the routing phase is
// judged by: each held-back task answered two ways, routed (through the
// gateway as model "songbird", so the routing table chooses) and
// frontier-only (straight to the frontier target), graded the same way.
//
// The two arms answer the same tasks, so the comparison is paired. The
// interval for the difference in pass rate (routed minus frontier) is
// Newcombe's hybrid score interval for paired proportions (Newcombe 1998,
// method 10): Wilson score limits for each arm, combined with the phi
// correlation of the paired outcomes. It stays inside [-1, 1] and behaves
// at rates near 0 or 1 and at small counts, where the textbook Wald
// interval does not.
package compare

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/flightway01/songbird/internal/evals/score"
)

// Method names the paired interval, for the report.
const Method = "Newcombe hybrid score interval for paired proportions (1998, method 10), 95%"

// Outcome is one arm's answer to one task.
type Outcome struct {
	Passed   bool
	Ms       int64 // model time, request to last byte
	Tokens   int   // prompt + completion, as the endpoint reported them
	Cost     float64
	Priced   bool // a price was known for where it went
	Own      bool // served on the company's own hardware (where: own)
	Target   string
	Reason   string
	Recorded bool // false when this arm has no answer yet
}

// Pair is one task, answered both ways.
type Pair struct {
	Repo, Kind, Task string
	Routed, Frontier Outcome
	// Shared means the routed arm landed on the frontier target, so the
	// task was run once and counted for both arms.
	Shared bool
}

// Arm summarises one way of answering.
type Arm struct {
	Passed   int     `json:"passed"`
	Rate     float64 `json:"pass_rate"`
	Low      float64 `json:"interval_low"`
	High     float64 `json:"interval_high"`
	MedianMs int64   `json:"median_ms"`
	Tokens   int     `json:"tokens"`
	Cost     float64 `json:"cost"`
	Unpriced int     `json:"unpriced_tasks,omitempty"`
}

// Group is the comparison for one repo and kind, or overall ("*").
type Group struct {
	Repo     string `json:"repo"`
	Kind     string `json:"kind"`
	Tasks    int    `json:"tasks"`
	Routed   Arm    `json:"routed"`
	Frontier Arm    `json:"frontier"`

	Both         int `json:"both_passed"`
	RoutedOnly   int `json:"routed_only"`
	FrontierOnly int `json:"frontier_only"`
	Neither      int `json:"neither"`

	// Diff is routed minus frontier pass rate, with its paired interval.
	Diff     float64 `json:"difference"`
	DiffLow  float64 `json:"difference_low"`
	DiffHigh float64 `json:"difference_high"`

	Saving    float64 `json:"saving"`     // frontier cost minus routed cost
	SavingPct float64 `json:"saving_pct"` // of the frontier cost; 0 when that is 0
	OwnShare  float64 `json:"own_share"`  // of tasks the routed arm served on own hardware
	Shared    int     `json:"run_once"`   // tasks whose routed arm was the frontier target
}

// Summarise groups pairs by repo and kind (sorted), then overall.
func Summarise(pairs []Pair) (groups []Group, overall Group) {
	by := map[[2]string][]Pair{}
	for _, p := range pairs {
		k := [2]string{p.Repo, p.Kind}
		by[k] = append(by[k], p)
	}
	keys := make([][2]string, 0, len(by))
	for k := range by {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return kindRank(keys[i][1]) < kindRank(keys[j][1])
	})
	for _, k := range keys {
		groups = append(groups, summarise(k[0], k[1], by[k]))
	}
	return groups, summarise("*", "*", pairs)
}

func kindRank(k string) int {
	if i := slices.Index([]string{"build", "verify", "research"}, k); i >= 0 {
		return i
	}
	return 9
}

func summarise(repo, kind string, ps []Pair) Group {
	g := Group{Repo: repo, Kind: kind, Tasks: len(ps)}
	var rMs, fMs []time.Duration
	own := 0
	for _, p := range ps {
		r, f := p.Routed, p.Frontier
		switch {
		case r.Passed && f.Passed:
			g.Both++
		case r.Passed:
			g.RoutedOnly++
		case f.Passed:
			g.FrontierOnly++
		default:
			g.Neither++
		}
		add := func(a *Arm, o Outcome, ms *[]time.Duration) {
			if o.Passed {
				a.Passed++
			}
			*ms = append(*ms, time.Duration(o.Ms)*time.Millisecond)
			a.Tokens += o.Tokens
			a.Cost += o.Cost
			if !o.Priced {
				a.Unpriced++
			}
		}
		add(&g.Routed, r, &rMs)
		add(&g.Frontier, f, &fMs)
		if r.Own {
			own++
		}
		if p.Shared {
			g.Shared++
		}
	}
	fin := func(a *Arm, ms []time.Duration) {
		if g.Tasks > 0 {
			a.Rate = float64(a.Passed) / float64(g.Tasks)
		}
		a.Low, a.High = score.Wilson(a.Passed, g.Tasks)
		a.MedianMs = score.Percentile(ms, 0.5).Milliseconds()
	}
	fin(&g.Routed, rMs)
	fin(&g.Frontier, fMs)
	g.Diff, g.DiffLow, g.DiffHigh = PairedDiff(g.Both, g.RoutedOnly, g.FrontierOnly, g.Neither)
	g.Saving = g.Frontier.Cost - g.Routed.Cost
	if g.Frontier.Cost > 0 {
		g.SavingPct = 100 * g.Saving / g.Frontier.Cost
	}
	if g.Tasks > 0 {
		g.OwnShare = float64(own) / float64(g.Tasks)
	}
	return g
}

// PairedDiff is the difference in pass rate between two paired arms (first
// minus second) and its 95% interval, by Newcombe's method 10. a: both
// passed; b: only the first; c: only the second; d: neither.
func PairedDiff(a, b, c, d int) (diff, lo, hi float64) {
	n := a + b + c + d
	if n == 0 {
		return 0, -1, 1
	}
	fn := float64(n)
	p1, p2 := float64(a+b)/fn, float64(a+c)/fn
	l1, u1 := score.Wilson(a+b, n)
	l2, u2 := score.Wilson(a+c, n)
	// phi, with Newcombe's continuity adjustment when ad > bc.
	ad, bc := float64(a)*float64(d), float64(b)*float64(c)
	num := ad - bc
	if num > 0 {
		num = math.Max(num-fn/2, 0)
	}
	den := math.Sqrt(float64(a+b) * float64(c+d) * float64(a+c) * float64(b+d))
	phi := 0.0
	if den > 0 {
		phi = num / den
	}
	diff = p1 - p2
	dl := math.Sqrt(math.Max(sq(p1-l1)-2*phi*(p1-l1)*(u2-p2)+sq(u2-p2), 0))
	du := math.Sqrt(math.Max(sq(u1-p1)-2*phi*(u1-p1)*(p2-l2)+sq(p2-l2), 0))
	return diff, math.Max(diff-dl, -1), math.Min(diff+du, 1)
}

func sq(x float64) float64 { return x * x }

// Report is what eval compare writes with --out.
type Report struct {
	Generated      time.Time         `json:"generated"`
	Mode           string            `json:"mode"`
	Commits        map[string]string `json:"commits"` // repo -> commit the tasks came from
	Table          string            `json:"table,omitempty"`
	TableGenerated *time.Time        `json:"table_generated,omitempty"`
	RoutedVia      string            `json:"routed_via"`   // endpoint id, model "songbird"
	FrontierVia    string            `json:"frontier_via"` // endpoint id and call
	Method         string            `json:"difference_method"`
	CostNote       string            `json:"cost_note"`
	Groups         []Group           `json:"groups"`
	Overall        Group             `json:"overall"`
}

// CostNote says how costs were reckoned.
const CostNote = "cost = tokens x prices from the gateway config (backends[].prices, per million tokens); " +
	"models on own hardware cost 0 unless priced; tasks with no known price are counted as unpriced and add 0"

// JSON encodes the report.
func (r Report) JSON() []byte {
	b, _ := json.MarshalIndent(r, "", "  ")
	return append(b, '\n')
}

// Render is the human table.
func Render(r Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Held-back comparison, %s mode: routed (through the gateway as songbird) vs frontier only\n", r.Mode)
	fmt.Fprintf(&b, "difference = routed minus frontier pass rate; interval: %s\n\n", Method)
	fmt.Fprintf(&b, "%-12s %-8s %5s  %-20s  %-20s  %-15s  %-22s  %-15s  %-21s %s\n",
		"repo", "kind", "tasks", "routed pass", "frontier pass", "both/r/f/none", "difference", "median r/f", "cost r / f (saving)", "own")
	rows := append(slices.Clone(r.Groups), r.Overall)
	for _, g := range rows {
		repo, kind := g.Repo, g.Kind
		if repo == "*" {
			repo, kind = "overall", ""
		}
		fmt.Fprintf(&b, "%-12s %-8s %5d  %-20s  %-20s  %-15s  %-22s  %-15s  %-21s %3.0f%%\n",
			repo, kind, g.Tasks, arm(g.Routed), arm(g.Frontier),
			fmt.Sprintf("%d/%d/%d/%d", g.Both, g.RoutedOnly, g.FrontierOnly, g.Neither),
			fmt.Sprintf("%+.0f pts [%+.0f, %+.0f]", 100*g.Diff, 100*g.DiffLow, 100*g.DiffHigh),
			fmt.Sprintf("%s / %s", secs(g.Routed.MedianMs), secs(g.Frontier.MedianMs)),
			fmt.Sprintf("%s / %s (%s)", money(g.Routed.Cost), money(g.Frontier.Cost), savingText(g)),
			100*g.OwnShare)
	}
	o := r.Overall
	fmt.Fprintf(&b, "\ntokens: routed %d, frontier %d; %d of %d tasks routed to the frontier target were run once and counted for both arms\n",
		o.Routed.Tokens, o.Frontier.Tokens, o.Shared, o.Tasks)
	if o.Routed.Unpriced+o.Frontier.Unpriced > 0 {
		fmt.Fprintf(&b, "unpriced: %d routed and %d frontier answers went to a model with no price in the gateway config; they add 0\n",
			o.Routed.Unpriced, o.Frontier.Unpriced)
	}
	fmt.Fprintf(&b, "%s\n", CostNote)
	if o.Tasks < 20 {
		fmt.Fprintf(&b, "only %d tasks: the intervals are wide; read the counts, not the percentages\n", o.Tasks)
	}
	return b.String()
}

func arm(a Arm) string {
	return fmt.Sprintf("%3.0f%% [%.0f-%.0f%%]", 100*a.Rate, 100*a.Low, 100*a.High)
}

func secs(ms int64) string { return fmt.Sprintf("%.1fs", float64(ms)/1000) }

func money(x float64) string {
	if x == 0 {
		return "0"
	}
	if x < 0.01 {
		return fmt.Sprintf("%.4f", x)
	}
	return fmt.Sprintf("%.2f", x)
}

func savingText(g Group) string {
	if g.Frontier.Cost == 0 {
		return money(g.Saving)
	}
	return fmt.Sprintf("%.0f%%", g.SavingPct)
}
