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
			ModelMs: each.Milliseconds(), Time: time.Unix(int64(i), 0), PromptTokens: 10, CompletionTokens: 5})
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

	tab, ds := Build(cfg, Cells(rs, []string{"small", "mid", "big"}), time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC))
	if len(ds) != 3 {
		t.Fatalf("decisions: %+v", ds)
	}
	want := []struct{ target, evidence string }{
		{"local/mid", "mid passed 17 of 20 build tasks (median 41 s, 95% interval 64-95%); bar 80%"},
		{"frontier/big", "no local model passed: best was mid at 3 of 20 verify tasks (pass rate 15% below 80%; interval low end 5% below 60%); using the frontier model"},
		{"frontier/big", "no local model passed: best was small at 10 of 10 research tasks (10 tasks, the bar needs 20); using the frontier model"},
	}
	for i, w := range want {
		d := ds[i]
		if d.Target.Backend+"/"+d.Target.Model != w.target || d.Evidence != w.evidence {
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
	cfg.Bars = config.Bars{PassRate: 0.0001, LowerBound: 0, MinTasks: 1}
	rs := results("small", "payments", "build", 0, 30, time.Second)
	_, ds := Build(cfg, Cells(rs, nil), time.Now())
	if ds[0].Target.Backend != "frontier" || !strings.Contains(ds[0].Evidence, "passed none") {
		t.Fatalf("picked a model that passed nothing: %+v", ds[0])
	}
	if !strings.Contains(ds[1].Evidence, "no local model was scored on verify tasks") {
		t.Fatalf("unscored: %+v", ds[1])
	}
}
