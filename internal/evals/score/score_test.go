package score

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	gwconfig "github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/evals/config"
	"github.com/flightway01/songbird/internal/evals/tasks"
	"github.com/flightway01/songbird/internal/routing"
)

func TestWilson(t *testing.T) {
	cases := []struct {
		k, n   int
		lo, hi float64
	}{
		{0, 0, 0, 0},
		{0, 10, 0, 0.2775},
		{10, 10, 0.7225, 1},
		{17, 20, 0.6396, 0.9476},
		{3, 20, 0.0524, 0.3604},
	}
	for _, c := range cases {
		lo, hi := Wilson(c.k, c.n)
		if math.Abs(lo-c.lo) > 0.001 || math.Abs(hi-c.hi) > 0.001 {
			t.Errorf("Wilson(%d,%d) = %.4f,%.4f want %.4f,%.4f", c.k, c.n, lo, hi, c.lo, c.hi)
		}
	}
}

func TestPercentile(t *testing.T) {
	var ds []time.Duration
	for i := 1; i <= 10; i++ {
		ds = append(ds, time.Duration(i)*time.Second)
	}
	if Percentile(ds, 0.5) != 5*time.Second || Percentile(ds, 0.9) != 9*time.Second || Percentile(nil, 0.5) != 0 {
		t.Fatal("percentile")
	}
}

func results(model, repo, kind string, passed, run int, each time.Duration) []tasks.Result {
	var rs []tasks.Result
	for i := range run {
		rs = append(rs, tasks.Result{TaskID: fmt.Sprintf("%s-%s-%d", repo, kind, i), Repo: repo, Kind: kind, Set: tasks.SetTuning,
			Model: model, Passed: i < passed, Reason: map[bool]string{true: "passed", false: "tests-failed"}[i < passed],
			ModelMs: each.Milliseconds(), LoopMs: each.Milliseconds(), Time: time.Unix(int64(i), 0), PromptTokens: 10, CompletionTokens: 5,
			Mode: config.ModeLoop, Steps: 3, Tools: map[string]int{"read_file": 2}})
	}
	return rs
}

func TestLatestAndCells(t *testing.T) {
	rs := results("a", "r", "build", 1, 2, time.Second)
	again := rs[1]
	again.Passed, again.Reason, again.Time = true, "passed", time.Unix(100, 0)
	held := rs[0]
	held.TaskID, held.Set = "held-one", tasks.SetHeld
	rs = append(rs, again, held)
	got := Latest(rs, tasks.SetTuning)
	if len(got) != 2 || !got[1].Passed {
		t.Fatalf("latest: %+v", got)
	}
	cells := Cells(got, []string{"a"})
	if len(cells) != 1 || cells[0].Passed != 2 || cells[0].Run != 2 || cells[0].PromptTokens != 20 {
		t.Fatalf("cells: %+v", cells)
	}
	if out := Render(cells, 20); !strings.Contains(out, "100%") || !strings.Contains(out, "too few to decide: 2 tasks, the bar needs 20") {
		t.Fatalf("render:\n%s", out)
	}
}

const gwYAML = `
backends:
  - {id: local, kind: openai, base_url: "http://127.0.0.1:1/v1", where: own, models: [small, mid]}
  - {id: frontier, kind: anthropic, base_url: "https://example.com", where: frontier, models: [big]}
routing:
  rules:
    - name: default
      match: {model: songbird}
      targets: [{backend: local, model: small}, {backend: local, model: mid}, {backend: frontier, model: big}]
      fallback: unavailable
`

func evalCfg(t *testing.T) *config.Config {
	t.Helper()
	c, err := config.Parse([]byte(`
data_dir: /tmp/x
repos:
  - {name: payments, path: /tmp/p, lang: go}
endpoints:
  - {id: gw, base_url: "http://127.0.0.1:8080/v1"}
models:
  - {name: small, endpoint: gw, call: local/small, where: own}
  - {name: mid, endpoint: gw, call: local/mid, where: own}
  - {name: big, endpoint: gw, call: frontier/big, where: frontier}
frontier: {backend: frontier, model: big}
time_budget: {build: 60s, verify: 60s, research: 30s}
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestTable(t *testing.T) {
	cfg := evalCfg(t)
	var rs []tasks.Result
	// build: small is too slow, mid passes.
	rs = append(rs, results("small", "payments", "build", 20, 20, 90*time.Second)...)
	rs = append(rs, results("mid", "payments", "build", 17, 20, 41*time.Second)...)
	// verify: nobody passes; small passed nothing, mid 3 of 20.
	rs = append(rs, results("small", "payments", "verify", 0, 20, time.Second)...)
	rs = append(rs, results("mid", "payments", "verify", 3, 20, time.Second)...)
	// research: small passes every task but ran too few; the frontier model
	// is perfect but is never a local choice.
	rs = append(rs, results("small", "payments", "research", 10, 10, time.Second)...)
	rs = append(rs, results("big", "payments", "research", 20, 20, time.Second)...)

	tab, ds := Build(cfg, rs, time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC))
	if len(ds) != 8 || tab.Version != 2 {
		t.Fatalf("decisions: %+v", ds)
	}
	want := []struct{ target, evidence string }{
		{"local/mid", "mid passed 17 of 20 build tasks in loop mode (median 41 s, 95% interval 64-95%); bar 80%"},
		{"frontier/big", "no local model passed: best was mid at 3 of 20 verify tasks in loop mode (pass rate 15% below 80%; interval low end 5% below 60%); using the frontier model"},
		{"frontier/big", "no local model passed: best was small at 10 of 10 research tasks in loop mode (10 loop-mode tasks, the bar needs 20); using the frontier model"},
		{"frontier/big", "no local model met the bars in every kind (build, verify, research) in loop mode: best was small, held back by build tasks (build: median 90 s over the 60 s budget; verify: passed none;"},
		{"local/mid", "mid passed 17 of 20 build tasks in loop mode (median 41 s, 95% interval 64-95%), pooled across 1 repo; bar 80%"},
		{"frontier/big", "best was mid at 3 of 20 verify tasks in loop mode, pooled across 1 repo"},
		{"frontier/big", "best was small at 10 of 10 research tasks in loop mode, pooled across 1 repo (10 loop-mode tasks, the bar needs 20)"},
		{"frontier/big", "no local model met the bars in every kind (build, verify, research) in loop mode, pooled across 1 repo: best was small, held back by build tasks"},
	}
	for i, w := range want {
		d := ds[i]
		if d.Target.Backend+"/"+d.Target.Model != w.target || !strings.HasPrefix(d.Evidence, w.evidence) && !strings.Contains(d.Evidence, w.evidence) {
			t.Errorf("cell %d: %s/%s %q\nwant %s %q", i, d.Target.Backend, d.Target.Model, d.Evidence, w.target, w.evidence)
		}
	}
	// The gateway's own loader accepts it.
	gcfg, err := gwconfig.Parse([]byte(gwYAML))
	if err != nil {
		t.Fatal(err)
	}
	if errs := gcfg.Validate(); len(errs) > 0 {
		t.Fatal(errs)
	}
	if _, err := routing.ParseTable(tab.JSON(), gcfg); err != nil {
		t.Fatalf("gateway refused the table: %v\n%s", err, tab.JSON())
	}
}

func TestTableNeverPicksZero(t *testing.T) {
	cfg := evalCfg(t)
	cfg.Bars = config.Bars{PassRate: 0.0001, LowerBound: 0, MinTasks: 1, Mode: config.ModeLoop}
	rs := results("small", "payments", "build", 0, 30, time.Second)
	_, ds := Build(cfg, rs, time.Now())
	if ds[0].Target.Backend != "frontier" || !strings.Contains(ds[0].Evidence, "passed none") {
		t.Fatalf("picked a model that passed nothing: %+v", ds[0])
	}
	if !strings.Contains(ds[1].Evidence, "no local model was scored on verify tasks in loop mode") {
		t.Fatalf("unscored: %+v", ds[1])
	}
}

func TestWildcardsPoolAcrossRepos(t *testing.T) {
	cfg := evalCfg(t)
	cfg.Repos = append(cfg.Repos, config.Repo{Name: "web", Path: "/tmp/w", Lang: "node"})
	var rs []tasks.Result
	// Each repo alone has too few build tasks; pooled, mid clears the bar.
	rs = append(rs, results("mid", "payments", "build", 12, 12, time.Second)...)
	rs = append(rs, results("mid", "web", "build", 11, 12, time.Second)...)
	rs = append(rs, results("mid", "web", "research", 20, 20, time.Second)...)
	_, ds := Build(cfg, rs, time.Now())
	got := map[string]Decision{}
	for _, d := range ds {
		got[d.Repo+"|"+d.Task] = d
	}
	if d := got["payments|build"]; d.Model != "" || !strings.Contains(d.Evidence, "12 loop-mode tasks, the bar needs 20") {
		t.Errorf("payments build: %+v", d)
	}
	if d := got["*|build"]; d.Model != "mid" || !strings.Contains(d.Evidence, "mid passed 23 of 24 build tasks in loop mode") || !strings.Contains(d.Evidence, "pooled across 2 repos") {
		t.Errorf("pooled build: %+v", d)
	}
	// web has build and research: mid passes research but not build there.
	if d := got["web|*"]; d.Model != "" || !strings.Contains(d.Evidence, "held back by build tasks") {
		t.Errorf("web any: %+v", d)
	}
	// Pooled: build passes (23 of 24) and research passes (20 of 20).
	if d := got["*|*"]; d.Model != "mid" || !strings.Contains(d.Evidence, "pooled across 2 repos") {
		t.Errorf("any any: %+v", d)
	}
	if d := got["*|verify"]; d.Model != "" || !strings.Contains(d.Evidence, "no local model was scored on verify tasks in loop mode, pooled across 0 repos") {
		t.Errorf("pooled verify: %+v", d)
	}
}

func TestCutOffSaysSo(t *testing.T) {
	cfg := evalCfg(t)
	rs := results("mid", "payments", "build", 3, 20, time.Second)
	for i := 3; i < 16; i++ {
		rs[i].Reason = "cut-off"
	}
	_, ds := Build(cfg, rs, time.Now())
	if !strings.Contains(ds[0].Evidence, "13 of 17 failures were cut off by the output limit; raise max_tokens or context before trusting this") {
		t.Fatalf("evidence: %s", ds[0].Evidence)
	}
	if CutOff(Cells(rs, nil)[0]) == "" {
		t.Fatal("CutOff")
	}
}

func TestPctBelowNeverReadsAsTheBar(t *testing.T) {
	if got := pctBelow(0.5958, 0.6); got != "59.6%" {
		t.Errorf("got %s", got)
	}
	if got := pctBelow(0.2, 0.8); got != "20%" {
		t.Errorf("got %s", got)
	}
}

// The modes are never pooled: oneshot results do not decide a loop table,
// and the evidence says why the cell went to the frontier model.
func TestModesAreNeverPooled(t *testing.T) {
	cfg := evalCfg(t)
	one := results("mid", "payments", "research", 20, 20, time.Second)
	for i := range one {
		one[i].Mode = "" // recorded before loop mode: one-shot
	}
	loop := results("mid", "payments", "research", 5, 20, time.Second)
	_, ds := Build(cfg, append(append([]tasks.Result{}, one...), loop...), time.Now())
	if ds[2].Model != "" || !strings.Contains(ds[2].Evidence, "5 of 20 research tasks in loop mode") {
		t.Errorf("loop decides: %+v", ds[2])
	}
	_, ds = Build(cfg, one, time.Now())
	if ds[2].Model != "" || !strings.Contains(ds[2].Evidence, "no local model was scored on research tasks in loop mode") ||
		!strings.Contains(ds[2].Evidence, "there are oneshot results, but bars.mode is loop") {
		t.Errorf("only oneshot: %+v", ds[2])
	}
	cfg.Bars.Mode = config.ModeOneshot
	_, ds = Build(cfg, one, time.Now())
	if ds[2].Model != "mid" || !strings.Contains(ds[2].Evidence, "20 of 20 research tasks in oneshot mode") {
		t.Errorf("oneshot decides: %+v", ds[2])
	}
	cells := Cells(append(one, loop...), nil)
	if len(cells) != 2 || cells[0].Mode != "oneshot" || cells[1].Mode != "loop" || cells[1].Steps != 3 || cells[1].Tools["read_file"] != 40 {
		t.Errorf("cells: %+v", cells)
	}
	out := Render(cells, 0)
	if !strings.Contains(out, "mode") || !strings.Contains(out, "loop: median 3 steps; tool calls: read_file 40") {
		t.Errorf("render:\n%s", out)
	}
}
