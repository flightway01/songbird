package routing

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flightway01/songbird/internal/config"
)

const cfgYAML = `
backends:
  - {id: local, kind: openai, base_url: "http://127.0.0.1:1/v1", where: own, models: [small, mid]}
  - {id: frontier, kind: anthropic, base_url: "https://example.com", where: frontier, models: [big]}
routing:
  allow_direct: true
  rules:
    - name: pay-build
      match: {model: songbird, team: pay, repo: payments-api, task: build}
      targets: [{backend: frontier, model: big}]
      reason: "no local model has passed build tasks in payments-api; using the frontier model"
    - name: team-pay
      match: {team: pay}
      targets: [{backend: local, model: mid}]
    - name: research
      match: {task: research}
      targets: [{backend: frontier, model: big}, {backend: local, model: small}]
      fallback: unavailable
      reason: "research goes to the frontier model"
    - name: named
      match: {model: fast}
      targets: [{backend: local, model: small}]
    - name: default
      match: {model: songbird}
      targets: [{backend: local, model: small}, {backend: frontier, model: big}]
      fallback: unavailable
      reason: "local first by policy (no eval evidence yet)"
`

func cfg(t *testing.T, mutate func(*config.Config)) *config.Config {
	t.Helper()
	c, err := config.Parse([]byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(c)
	}
	if errs := c.Validate(); len(errs) > 0 {
		t.Fatal(errs)
	}
	return c
}

func names(d Decision) string {
	var s []string
	for _, t := range d.Targets {
		s = append(s, t.Name())
	}
	return strings.Join(s, ",")
}

func TestRuleOrderAndMatchFields(t *testing.T) {
	t.Parallel()
	r := New(cfg(t, nil), nil)
	cases := []struct {
		req          Request
		rule, target string
		fallback     bool
	}{
		{Request{Model: "songbird"}, "default", "local/small,frontier/big", true},
		{Request{Model: "songbird", Team: "pay", Repo: "payments-api", Task: "build"}, "pay-build", "frontier/big", false},
		{Request{Model: "songbird", Team: "pay", Repo: "other", Task: "build"}, "team-pay", "local/mid", false},
		{Request{Model: "anything", Team: "pay"}, "team-pay", "local/mid", false},
		{Request{Model: "songbird", Task: "research"}, "research", "frontier/big,local/small", true},
		{Request{Model: "fast"}, "named", "local/small", false},
	}
	for _, c := range cases {
		d, err := r.Decide(c.req)
		if err != nil {
			t.Errorf("%+v: %v", c.req, err)
			continue
		}
		if d.Rule != c.rule || names(d) != c.target || d.Fallback != c.fallback {
			t.Errorf("%+v: got rule %s targets %s fallback %v", c.req, d.Rule, names(d), d.Fallback)
		}
	}
	d, _ := r.Decide(Request{Model: "songbird"})
	if d.Reason != `rule "default": local first by policy (no eval evidence yet)` {
		t.Errorf("reason %q", d.Reason)
	}
	d, _ = r.Decide(Request{Model: "fast"})
	if d.Reason != `rule "named": matched` {
		t.Errorf("reason without text %q", d.Reason)
	}
	if _, err := r.Decide(Request{Model: "gpt-unknown"}); !errors.Is(err, ErrNoRoute) {
		t.Errorf("unknown model: %v", err)
	}
}

func TestDirect(t *testing.T) {
	t.Parallel()
	r := New(cfg(t, nil), nil)
	d, err := r.Decide(Request{Model: "local/mid"})
	if err != nil || d.Rule != RuleDirect || names(d) != "local/mid" || d.Fallback || !strings.HasPrefix(d.Reason, "direct:") {
		t.Errorf("direct: %+v %v", d, err)
	}
	for _, m := range []string{"local/big", "nowhere/small", "local/"} {
		if _, err := r.Decide(Request{Model: m}); !errors.Is(err, ErrNoRoute) {
			t.Errorf("%s: %v", m, err)
		}
	}
	off := New(cfg(t, func(c *config.Config) { c.Routing.AllowDirect = false }), nil)
	if _, err := off.Decide(Request{Model: "local/mid"}); !errors.Is(err, ErrNoRoute) {
		t.Errorf("direct while off: %v", err)
	}
}

func TestParseTask(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"", "build", "verify", "research"} {
		if _, err := ParseTask(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"Build", "deploy", " build"} {
		if _, err := ParseTask(bad); !errors.Is(err, ErrBadTask) {
			t.Errorf("%q accepted", bad)
		}
	}
}

const tableJSON = `{"version":1,"generated":"2026-12-01T00:00:00Z","source":"prototype run",
 "cells":[{"repo":"payments-api","task":"verify","target":{"backend":"local","model":"mid"},"evidence":"passed 9 of 10 verify tasks"}]}`

func TestTable(t *testing.T) {
	t.Parallel()
	// The default rule allows local/mid, so the cell may choose it.
	allowMid := func(c *config.Config) {
		c.Routing.Rules[4].Targets = append(c.Routing.Rules[4].Targets, config.Target{Backend: "local", Model: "mid"})
	}
	c := cfg(t, allowMid)
	tab, err := ParseTable([]byte(tableJSON), c)
	if err != nil {
		t.Fatal(err)
	}
	r := New(c, tab)
	// Hit: the cell's target first, then the rule's others (fallback allowed).
	d, _ := r.Decide(Request{Model: "songbird", Repo: "payments-api", Task: "verify"})
	if !d.Table || names(d) != "local/mid,local/small,frontier/big" ||
		d.TableRow != RowExact ||
		d.Reason != `table: passed 9 of 10 verify tasks (answered by the row for this repo and task; task verify; rule "default")` {
		t.Errorf("hit: %s %q", names(d), d.Reason)
	}
	// Miss: no repo, other task, or a named model.
	for _, req := range []Request{
		{Model: "songbird", Task: "verify"},
		{Model: "songbird", Repo: "payments-api", Task: "build"},
		{Model: "fast", Repo: "payments-api", Task: "verify"},
	} {
		if d, _ := r.Decide(req); d.Table {
			t.Errorf("unexpected table hit for %+v", req)
		}
	}
	// A rule without fallback keeps only the cell's target.
	c2 := cfg(t, func(c *config.Config) { allowMid(c); c.Routing.Rules[4].Fallback = config.FallbackNone })
	tab2, _ := ParseTable([]byte(tableJSON), c2)
	d, _ = New(c2, tab2).Decide(Request{Model: "songbird", Repo: "payments-api", Task: "verify"})
	if names(d) != "local/mid" {
		t.Errorf("no-fallback rule: %s", names(d))
	}
	// Rules say what is allowed: a cell naming a target outside the matched
	// rule is ignored, and the reason says so without client text.
	c3 := cfg(t, nil)
	tab3, _ := ParseTable([]byte(tableJSON), c3)
	d, _ = New(c3, tab3).Decide(Request{Model: "songbird", Repo: "payments-api", Task: "verify"})
	if d.Table || names(d) != "local/small,frontier/big" || !strings.HasSuffix(d.Reason, "names a target this rule does not allow, so it was ignored") ||
		strings.Contains(d.Reason, "payments-api") {
		t.Errorf("cell outside the rule: %s %q", names(d), d.Reason)
	}
}

func TestTableValidation(t *testing.T) {
	t.Parallel()
	c := cfg(t, nil)
	bad := `{"version":3,"generated":"2026-12-01T00:00:00Z","source":"x","cells":[
	 {"repo":"","task":"deploy","target":{"backend":"nowhere","model":"x"},"evidence":""},
	 {"repo":"a","task":"build","target":{"backend":"local","model":"big"},"evidence":"e"},
	 {"repo":"a","task":"build","target":{"backend":"local","model":"small"},"evidence":"e"}]}`
	_, err := ParseTable([]byte(bad), c)
	if err == nil {
		t.Fatal("bad table accepted")
	}
	for _, w := range []string{"cells[0].repo", "cells[0].task", `cells[0].target.backend: no backend with id "nowhere"`,
		"version: must be 1 or 2", "cells[0].evidence", `cells[1].target.model: backend "local" does not list model "big"`, "cells[2]: duplicate cell"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("missing %q in:\n%v", w, err)
		}
	}
	for _, b := range []string{`{"version":1,"generated":"2026-12-01T00:00:00Z","extra":1}`, `{"version":1}{}`, `[`, `{"version":1}`} {
		if _, err := ParseTable([]byte(b), c); err == nil {
			t.Errorf("accepted %s", b)
		}
	}
	p := filepath.Join(t.TempDir(), "t.json")
	os.WriteFile(p, []byte(tableJSON), 0o600)
	if tab, err := LoadTable(p, c); err != nil || tab == nil {
		t.Errorf("LoadTable: %v", err)
	}
	if tab, err := LoadTable("", c); err != nil || tab != nil {
		t.Error("empty path should mean no table")
	}
	if _, err := LoadTable(p+".missing", c); err == nil {
		t.Error("missing file accepted")
	}
}

func TestHeaderSafeAndFellBack(t *testing.T) {
	t.Parallel()
	if got := HeaderSafe("a\r\nb\té"); got != "a??b??" {
		t.Errorf("HeaderSafe = %q", got)
	}
	long := HeaderSafe(strings.Repeat("x", 2000))
	if len(long) != MaxHeaderReason {
		t.Errorf("len %d", len(long))
	}
	r := FellBack(`rule "default": local first`, []string{"local/small: could not connect"}, Target{Backend: config.Backend{ID: "frontier"}, Model: "big"})
	if r != `rule "default": local first; local/small: could not connect; fell back to frontier/big` {
		t.Errorf("FellBack = %q", r)
	}
}

func TestModelPatternRules(t *testing.T) {
	t.Parallel()
	c := cfg(t, func(c *config.Config) {
		// An exact rule before a pattern wins by order; the pattern catches the rest.
		c.Routing.Rules = append(c.Routing.Rules,
			config.Rule{Name: "claude-exact", Match: config.Match{Model: "claude-pinned"}, Targets: []config.Target{{Backend: "local", Model: "small"}}, Fallback: config.FallbackNone},
			config.Rule{Name: "claude-any", Match: config.Match{Model: "claude-*"}, Targets: []config.Target{{Backend: "frontier", Model: "big"}, {Backend: "local", Model: "small"}, {Backend: "local", Model: "mid"}}, Fallback: config.FallbackUnavailable},
		)
	})
	tab, err := ParseTable([]byte(tableJSON), c)
	if err != nil {
		t.Fatal(err)
	}
	r := New(c, tab)
	if d, err := r.Decide(Request{Model: "claude-opus-x"}); err != nil || d.Rule != "claude-any" || names(d) != "frontier/big,local/small,local/mid" {
		t.Errorf("pattern: %+v %v", d, err)
	}
	if d, _ := r.Decide(Request{Model: "claude-pinned", Repo: "payments-api", Task: "verify"}); d.Rule != "claude-exact" || d.Table {
		t.Errorf("exact before pattern: %+v", d)
	}
	// A pattern match lets the table choose, like the virtual model.
	d, _ := r.Decide(Request{Model: "claude-opus-x", Repo: "payments-api", Task: "verify"})
	if !d.Table || names(d) != "local/mid,frontier/big,local/small" {
		t.Errorf("table on pattern: %s %q", names(d), d.Reason)
	}
	if _, err := r.Decide(Request{Model: "xclaude-1"}); !errors.Is(err, ErrNoRoute) {
		t.Errorf("anchored: %v", err)
	}
}

// Version 2 wildcard rows and the lookup order.
const wildJSON = `{"version":2,"generated":"2026-12-01T00:00:00Z","source":"evals",
 "cells":[
  {"repo":"payments-api","task":"verify","target":{"backend":"local","model":"mid"},"evidence":"exact"},
  {"repo":"payments-api","task":"*","target":{"backend":"local","model":"small"},"evidence":"repo any"},
  {"repo":"*","task":"build","target":{"backend":"frontier","model":"big"},"evidence":"pooled build"},
  {"repo":"*","task":"*","target":{"backend":"local","model":"mid"},"evidence":"any any"}]}`

func TestWildcardRows(t *testing.T) {
	t.Parallel()
	c := cfg(t, func(c *config.Config) {
		c.Routing.Rules[4].Targets = append(c.Routing.Rules[4].Targets, config.Target{Backend: "local", Model: "mid"})
	})
	tab, err := ParseTable([]byte(wildJSON), c)
	if err != nil {
		t.Fatal(err)
	}
	r := New(c, tab)
	for _, tc := range []struct {
		repo, task, row, first, words string
	}{
		{"payments-api", "verify", RowExact, "local/mid", "the row for this repo and task"},
		{"payments-api", "build", RowAnyRepoTask, "frontier/big", "the row for this task pooled across repos"}, // known repo, no cell for the task
		{"unknown-repo", "build", RowAnyRepoTask, "frontier/big", "pooled across repos"},
		{"", "build", RowAnyRepoTask, "frontier/big", "pooled across repos"},
		{"payments-api", "", RowRepoAnyTask, "local/small", "the row for this repo and any task"},
		// No (*, research) row: (*, *) answers, but the "research" rule does
		// not allow its target, so it is ignored and the reason says so.
		{"payments-api", "research", "", "frontier/big", "answer (the row for any repo and any task) names a target this rule does not allow"},
		{"unknown-repo", "", RowAnyAny, "local/mid", "any repo and any task"},
		{"", "", RowAnyAny, "local/mid", "any repo and any task"},
	} {
		d, err := r.Decide(Request{Model: "songbird", Repo: tc.repo, Task: tc.task})
		if err != nil || d.TableRow != tc.row || d.Targets[0].Name() != tc.first || !strings.Contains(d.Reason, tc.words) {
			t.Errorf("%q/%q: row %q first %s reason %q", tc.repo, tc.task, d.TableRow, d.Targets[0].Name(), d.Reason)
		}
	}
	// A row whose target the rule does not allow is the answer, and is ignored.
	c2 := cfg(t, nil)
	tab2, err := ParseTable([]byte(wildJSON), c2)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := New(c2, tab2).Decide(Request{Model: "songbird", Repo: "x"})
	if d.Table || d.TableRow != "" || names(d) != "local/small,frontier/big" ||
		!strings.Contains(d.Reason, "the routing table's answer (the row for any repo and any task) names a target this rule does not allow") {
		t.Errorf("disallowed wildcard: %s %q", names(d), d.Reason)
	}
	// Wildcards need version 2 and stand alone.
	for _, bad := range []string{
		strings.Replace(wildJSON, `"version":2`, `"version":1`, 1),
		strings.Replace(wildJSON, `"repo":"payments-api","task":"*"`, `"repo":"pay*","task":"*"`, 1),
	} {
		if _, err := ParseTable([]byte(bad), c); err == nil {
			t.Errorf("accepted: %.80s", bad)
		}
	}
}
