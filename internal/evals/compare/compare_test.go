package compare

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func near(a, b float64) bool { return math.Abs(a-b) < 5e-4 }

func TestPairedDiff(t *testing.T) {
	// Worked by hand: Wilson limits 0.8654-0.9890 for 48/50 and
	// 0.6264-0.8570 for 38/50, phi = -24/sqrt(48*2*38*12).
	d, lo, hi := PairedDiff(36, 12, 2, 0)
	if !near(d, 0.2) || !near(lo, 0.0569) || !near(hi, 0.3404) {
		t.Errorf("36,12,2,0: %.4f [%.4f, %.4f]", d, lo, hi)
	}
	// Identical arms: zero difference, an interval around it.
	d, lo, hi = PairedDiff(5, 0, 0, 0)
	if d != 0 || lo >= 0 || hi <= 0 || !near(lo, -hi) {
		t.Errorf("identical: %.4f [%.4f, %.4f]", d, lo, hi)
	}
	// Bounded by [-1, 1] at the extremes.
	if d, lo, hi = PairedDiff(0, 5, 0, 0); d != 1 || hi != 1 || lo <= 0 {
		t.Errorf("all routed only: %.4f [%.4f, %.4f]", d, lo, hi)
	}
	// Swapping the arms mirrors the interval.
	d1, lo1, hi1 := PairedDiff(10, 3, 1, 6)
	d2, lo2, hi2 := PairedDiff(10, 1, 3, 6)
	if !near(d1, -d2) || !near(lo1, -hi2) || !near(hi1, -lo2) {
		t.Errorf("not mirrored: %.4f [%.4f %.4f] vs %.4f [%.4f %.4f]", d1, lo1, hi1, d2, lo2, hi2)
	}
	if _, lo, hi := PairedDiff(0, 0, 0, 0); lo != -1 || hi != 1 {
		t.Error("no tasks should say nothing")
	}
}

func TestSummarise(t *testing.T) {
	own := Outcome{Passed: true, Ms: 1000, Tokens: 100, Priced: true, Own: true, Recorded: true}
	fr := func(pass bool) Outcome {
		return Outcome{Passed: pass, Ms: 3000, Tokens: 200, Cost: 0.01, Priced: true, Recorded: true}
	}
	pairs := []Pair{
		{Repo: "api", Kind: "research", Routed: own, Frontier: fr(true)},
		{Repo: "api", Kind: "research", Routed: Outcome{Ms: 1000, Priced: true, Own: true}, Frontier: fr(true)},
		{Repo: "api", Kind: "build", Routed: fr(true), Frontier: fr(true), Shared: true},
		{Repo: "web", Kind: "build", Routed: fr(false), Frontier: fr(false), Shared: true},
	}
	groups, o := Summarise(pairs)
	if len(groups) != 3 || groups[0].Kind != "build" || groups[1].Kind != "research" || groups[2].Repo != "web" {
		t.Fatalf("order: %+v", groups)
	}
	res := groups[1]
	if res.Both != 1 || res.FrontierOnly != 1 || res.Routed.Passed != 1 || res.OwnShare != 1 || res.Routed.Cost != 0 ||
		!near(res.Frontier.Cost, 0.02) || !near(res.SavingPct, 100) || res.Routed.MedianMs != 1000 {
		t.Errorf("research: %+v", res)
	}
	if o.Tasks != 4 || o.Shared != 2 || o.Both != 2 || o.FrontierOnly != 1 || o.Neither != 1 || !near(o.OwnShare, 0.5) ||
		!near(o.Saving, 0.02) || !near(o.SavingPct, 50) {
		t.Errorf("overall: %+v", o)
	}
	r := Report{Groups: groups, Overall: o, Method: Method, CostNote: CostNote}
	out := Render(r)
	for _, w := range []string{"overall", "2/0/1/1", "Newcombe", "own machines cost 0", "2 of 4 tasks routed to the frontier target were run once", "only 4 tasks"} {
		if !strings.Contains(out, w) {
			t.Errorf("render lacks %q:\n%s", w, out)
		}
	}
	var back Report
	if err := json.Unmarshal(r.JSON(), &back); err != nil || back.Overall.Both != 2 {
		t.Errorf("json: %v %+v", err, back.Overall)
	}
}
