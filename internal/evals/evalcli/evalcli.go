// Package evalcli implements `songbird eval`: build verified tasks from a
// repository, run a model over them, show scores, write the routing table.
package evalcli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	gwconfig "github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/evals/config"
	"github.com/flightway01/songbird/internal/evals/model"
	"github.com/flightway01/songbird/internal/evals/sandbox"
	"github.com/flightway01/songbird/internal/evals/score"
	"github.com/flightway01/songbird/internal/evals/tasks"
	"github.com/flightway01/songbird/internal/routing"
)

// Exit codes, as in package cli.
const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
)

const usage = `Usage: songbird eval <subcommand> --config FILE [flags]

Subcommands:
  build      Build verified tasks for each repo (or --repo NAME)
  run        Run one model (--model NAME) over the tasks and grade it
  scores     Show scores per repo, kind and model
  table      Write the gateway routing table from the scores
  selfcheck  Grade each task's original code (must pass) and a stub (must fail)
  compare    On the held-back set: routed through the gateway vs frontier only

Run 'songbird eval <subcommand> -h' for its flags.
`

// Run is the `songbird eval` command.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stdout, usage)
		return exitOK
	}
	sub := map[string]func(context.Context, []string, io.Writer, io.Writer) int{
		"build": runBuild, "run": runRun, "scores": runScores, "table": runTable, "selfcheck": runSelfcheck,
		"compare": runCompare,
	}[args[0]]
	if sub == nil {
		fmt.Fprintf(stderr, "songbird eval: unknown subcommand %q\n\n%s", args[0], usage)
		return exitUsage
	}
	return sub(ctx, args[1:], stdout, stderr)
}

type common struct {
	fs       *flag.FlagSet
	config   *string
	unsafe   *bool
	repo     *string
	cfg      *config.Config
	layout   tasks.Layout
	runner   sandbox.Runner
	runners  map[string]sandbox.Runner
	diagnose sandbox.Runner
	logMu    sync.Mutex
	stderr   io.Writer
	needsBox bool
}

func newCommon(name string, stderr io.Writer, sandboxed bool) *common {
	c := &common{fs: flag.NewFlagSet("eval "+name, flag.ContinueOnError), stderr: stderr, needsBox: sandboxed}
	c.fs.SetOutput(stderr)
	c.config = c.fs.String("config", "songbird-evals.yaml", "evals config file")
	c.repo = c.fs.String("repo", "", "only this repo")
	if sandboxed {
		c.unsafe = c.fs.Bool("unsafe-no-sandbox", false, "run tests WITHOUT isolation (trusted code and machine only)")
	}
	return c
}

// parse returns an exit code, or -1 to continue.
func (c *common) parse(args []string) int {
	if err := c.fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return exitUsage
	}
	if c.fs.NArg() > 0 {
		fmt.Fprintf(c.stderr, "songbird %s: unexpected argument %q\n", c.fs.Name(), c.fs.Arg(0))
		return exitUsage
	}
	cfg, err := config.Load(*c.config)
	if err != nil {
		fmt.Fprintf(c.stderr, "songbird %s: %v\n", c.fs.Name(), err)
		return exitError
	}
	c.cfg = cfg
	c.layout = tasks.Layout{Dir: cfg.DataDir}
	if *c.repo != "" {
		if _, ok := cfg.Repo(*c.repo); !ok {
			fmt.Fprintf(c.stderr, "songbird %s: no repo %q in the config\n", c.fs.Name(), *c.repo)
			return exitUsage
		}
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		fmt.Fprintf(c.stderr, "songbird %s: %v\n", c.fs.Name(), err)
		return exitError
	}
	return -1
}

// box sets up the sandbox for the commands that run code. It is called after
// a command has checked its own arguments, so a mistyped argument is reported
// as that, on any system, and not as a missing sandbox. It returns an exit
// code, or -1 to continue.
func (c *common) box() int {
	cfg := c.cfg
	if c.needsBox {
		if *c.unsafe {
			fmt.Fprintln(c.stderr, "WARNING: --unsafe-no-sandbox: model-written code will run with your user's full access, "+
				"network included. Use this only on a machine and repository you can afford to lose.")
		}
		r, err := sandbox.New(sandbox.Options{Unsafe: *c.unsafe, AllowLoopback: cfg.Sandbox.AllowLoopback})
		if err != nil {
			fmt.Fprintf(c.stderr, "songbird %s: %v\n", c.fs.Name(), err)
			return exitError
		}
		c.runner = r
		// Each repo may allow loopback on its own.
		c.runners = map[string]sandbox.Runner{}
		for _, repo := range cfg.Repos {
			if repo.AllowLoopback && !*c.unsafe {
				if c.runners[repo.Name], err = sandbox.New(sandbox.Options{AllowLoopback: true}); err != nil {
					fmt.Fprintf(c.stderr, "songbird %s: %v\n", c.fs.Name(), err)
					return exitError
				}
			}
		}
		// Diagnosis of failing baselines: the repo's own tests, again, with
		// loopback allowed, to tell "needs network" from "fails".
		if !*c.unsafe && !cfg.Sandbox.AllowLoopback {
			c.diagnose, _ = sandbox.New(sandbox.Options{AllowLoopback: true})
		}
	}
	return -1
}

func (c *common) logf(format string, args ...any) {
	c.logMu.Lock()
	defer c.logMu.Unlock()
	fmt.Fprintf(c.stderr, time.Now().Format("15:04:05")+" "+format+"\n", args...)
}

func (c *common) repos() []config.Repo {
	if *c.repo == "" {
		return c.cfg.Repos
	}
	r, _ := c.cfg.Repo(*c.repo)
	return []config.Repo{r}
}

// runnerFor is the runner for one repo.
func (c *common) runnerFor(r config.Repo) sandbox.Runner {
	if x, ok := c.runners[r.Name]; ok {
		return x
	}
	return c.runner
}

func (c *common) engine(r config.Repo, m tasks.Manifest) (*tasks.Engine, error) {
	ad, err := tasks.Adapter(r.Lang)
	if err != nil {
		return nil, err
	}
	return &tasks.Engine{Layout: c.layout, Runner: c.runnerFor(r), Adapter: ad, Repo: r.Name, Tree: m.Source.Tree,
		TestTimeout: c.cfg.Sandbox.TestTimeout.D(), OutputCap: c.cfg.Sandbox.OutputCap}, nil
}

func runBuild(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommon("build", stderr, true)
	if code := c.parse(args); code >= 0 {
		return code
	}
	if code := c.box(); code >= 0 {
		return code
	}
	for _, r := range c.repos() {
		m, ts, err := tasks.Build(ctx, c.layout, tasks.BuildOptions{
			Repo: r, Seed: c.cfg.Seed, HeldBackPercent: c.cfg.HeldBackPercent, Runner: c.runnerFor(r), Diagnose: c.diagnose,
			TestTimeout: c.cfg.Sandbox.TestTimeout.D(), OutputCap: c.cfg.Sandbox.OutputCap,
			Concurrency: c.cfg.Sandbox.Concurrency, Log: c.logf,
		})
		if err == nil {
			err = c.layout.SaveTasks(m, ts)
		}
		if err != nil {
			fmt.Fprintf(stderr, "songbird eval build: %s: %v\n", r.Name, err)
			_ = os.RemoveAll(c.layout.Work())
			return exitError
		}
		writeManifest(stdout, m, ts)
	}
	_ = os.RemoveAll(c.layout.Work())
	return exitOK
}

func writeManifest(w io.Writer, m tasks.Manifest, ts []tasks.Task) {
	sets := map[string]map[string]int{}
	for _, t := range ts {
		if sets[t.Kind] == nil {
			sets[t.Kind] = map[string]int{}
		}
		sets[t.Kind][t.Set]++
	}
	fmt.Fprintf(w, "repo %s (%s) at commit %s, sandbox %s\n", m.Repo, m.Lang, m.Source.Commit[:12], m.Sandbox)
	fmt.Fprintf(w, "  units found: %d; tried: %d\n", m.Units, m.Tried)
	for _, k := range config.Kinds {
		fmt.Fprintf(w, "  %-8s kept %3d  (tuning %d, held back %d)\n", k, m.Kept[k], sets[k][tasks.SetTuning], sets[k][tasks.SetHeld])
	}
	keys := make([]string, 0, len(m.Skipped))
	for k := range m.Skipped {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintln(w, "  skipped:")
	for _, k := range keys {
		fmt.Fprintf(w, "    %4d  %s\n", m.Skipped[k], k)
	}
}

// selectTasks picks tasks by repo, kind and set, at most limit per repo ×
// kind. Order is by task id, which is a hash, so the choice is
// deterministic and unbiased.
//
// In loop mode a task with no loop form (a research question built before
// loop mode, or one a single search answers) is left out.
func selectTasks(ts []tasks.Task, kind, set string, limit int, mode string) []tasks.Task {
	var out []tasks.Task
	count := map[[2]string]int{}
	ts = slices.Clone(ts)
	sort.Slice(ts, func(i, j int) bool { return ts[i].ID < ts[j].ID })
	for _, t := range ts {
		if (kind != "" && t.Kind != kind) || (set != "all" && t.Set != set) {
			continue
		}
		if mode == config.ModeLoop && tasks.LoopPrompt(t) == "" {
			continue
		}
		k := [2]string{t.Repo, t.Kind}
		if limit > 0 && count[k] >= limit {
			continue
		}
		count[k]++
		out = append(out, t)
	}
	return out
}

func runRun(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommon("run", stderr, true)
	modelName := c.fs.String("model", "", "model name from the config (required)")
	kind := c.fs.String("kind", "", "only this kind: build, verify or research")
	set := c.fs.String("set", tasks.SetTuning, "tuning, held or all")
	limit := c.fs.Int("limit", 0, "at most this many tasks per repo and kind (0: all)")
	mode := c.fs.String("mode", "", "oneshot or loop (default: bars.mode from the config)")
	if code := c.parse(args); code >= 0 {
		return code
	}
	if code := c.checkMode(mode); code >= 0 {
		return code
	}
	m, ok := c.cfg.Model(*modelName)
	if !ok {
		fmt.Fprintf(stderr, "songbird eval run: --model must name a model in the config, got %q\n", *modelName)
		return exitUsage
	}
	if *set != tasks.SetTuning && *set != tasks.SetHeld && *set != "all" {
		fmt.Fprintln(stderr, "songbird eval run: --set must be tuning, held or all")
		return exitUsage
	}
	if *kind != "" && !slices.Contains(config.Kinds, *kind) {
		fmt.Fprintln(stderr, "songbird eval run: --kind must be build, verify or research")
		return exitUsage
	}
	if code := c.box(); code >= 0 {
		return code
	}
	ep, _ := c.cfg.Endpoint(m.Endpoint)
	key := ""
	if ep.KeyEnv != "" {
		if key = os.Getenv(ep.KeyEnv); key == "" {
			fmt.Fprintf(stderr, "songbird eval run: endpoint %s needs a key in $%s\n", ep.ID, ep.KeyEnv)
			return exitError
		}
	}
	engines := map[string]*tasks.Engine{}
	var all []tasks.Task
	for _, r := range c.repos() {
		man, ts, err := c.layout.LoadTasks(r.Name)
		if err != nil {
			fmt.Fprintf(stderr, "songbird eval run: %v\n", err)
			return exitError
		}
		if engines[r.Name], err = c.engine(r, man); err != nil {
			fmt.Fprintf(stderr, "songbird eval run: %v\n", err)
			return exitError
		}
		all = append(all, selectTasks(ts, *kind, *set, *limit, *mode)...)
	}
	maxTokens, timeout := c.cfg.Limits(m.MaxTokens, m.Timeout)
	loop := c.cfg.LoopFor(m.Loop)
	c.logf("running %s on %d tasks in %s mode (set %s, limit %d per repo and kind; max_tokens %d, timeout %s)", m.Name, len(all), *mode, *set, *limit, maxTokens, timeout)
	if *mode == config.ModeLoop {
		c.logf("loop limits: %d steps, %d tokens, %s per task", loop.MaxSteps, loop.MaxTokens, loop.MaxTime)
	}
	start := time.Now()
	rs, err := tasks.RunModel(ctx, all, tasks.RunOptions{
		Model: m.Name, Call: m.Call, Endpoint: ep.ID,
		Client: &model.Client{BaseURL: ep.BaseURL, Key: key}, Extra: m.Extra,
		Timeout: timeout.D(), MaxTokens: maxTokens, Temperature: c.cfg.Run.Temperature,
		CallConcurrency: c.cfg.Run.Concurrency, GradeConcurrency: c.cfg.Sandbox.Concurrency,
		Engines: engines, Out: c.layout.Results(m.Name), Log: c.logf,
		Mode: *mode, Loop: loop,
	})
	_ = os.RemoveAll(c.layout.Work())
	if err != nil {
		fmt.Fprintf(stderr, "songbird eval run: %v\n", err)
		return exitError
	}
	c.logf("done in %s", time.Since(start).Round(time.Second))
	cut := 0
	for _, r := range rs {
		if r.Reason == "cut-off" {
			cut++
		}
	}
	if len(rs) > 0 && 4*cut > len(rs) {
		fmt.Fprintf(stderr, "WARNING: %d of %d answers from %s were cut off by the output or context limit (max_tokens %d). "+
			"These scores measure the limit, not the model: raise max_tokens (per model in the config) or the context and run again.\n",
			cut, len(rs), m.Name, maxTokens)
	}
	fmt.Fprint(stdout, score.Render(score.Cells(rs, []string{m.Name}), c.cfg.Bars.MinTasks))
	return exitOK
}

// checkMode defaults --mode to bars.mode and checks it; -1 means go on.
func (c *common) checkMode(mode *string) int {
	if *mode == "" {
		*mode = c.cfg.Bars.Mode
	}
	if !slices.Contains(config.Modes, *mode) {
		fmt.Fprintf(c.stderr, "songbird %s: --mode must be oneshot or loop\n", c.fs.Name())
		return exitUsage
	}
	return -1
}

// results reads every model's latest result per task in the set.
func (c *common) results(set string) ([]tasks.Result, error) {
	var rs []tasks.Result
	for _, m := range c.cfg.Models {
		r, err := c.layout.LoadResults(m.Name)
		if err != nil {
			return nil, err
		}
		rs = append(rs, r...)
	}
	rs = score.Latest(rs, set)
	if *c.repo != "" {
		rs = slices.DeleteFunc(rs, func(r tasks.Result) bool { return r.Repo != *c.repo })
	}
	return rs, nil
}

func (c *common) order() []string {
	var order []string
	for _, m := range c.cfg.Models {
		order = append(order, m.Name)
	}
	return order
}

func (c *common) cells(set string) ([]score.Cell, error) {
	rs, err := c.results(set)
	if err != nil {
		return nil, err
	}
	return score.Cells(rs, c.order()), nil
}

func runScores(_ context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommon("scores", stderr, false)
	set := c.fs.String("set", tasks.SetTuning, "tuning, held or all")
	if code := c.parse(args); code >= 0 {
		return code
	}
	if *set == "all" {
		*set = ""
	}
	cells, err := c.cells(*set)
	if err != nil {
		fmt.Fprintf(stderr, "songbird eval scores: %v\n", err)
		return exitError
	}
	if len(cells) == 0 {
		fmt.Fprintln(stdout, "no results yet (run: songbird eval run --model NAME)")
		return exitOK
	}
	fmt.Fprint(stdout, score.Render(cells, c.cfg.Bars.MinTasks))
	return exitOK
}

func runTable(_ context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommon("table", stderr, false)
	out := c.fs.String("out", "", "where to write the table (default: DATA_DIR/routing-table.json)")
	gw := c.fs.String("gateway-config", "", "check the table with the gateway's own loader against this gateway config")
	if code := c.parse(args); code >= 0 {
		return code
	}
	rs, err := c.results(tasks.SetTuning)
	if err != nil {
		fmt.Fprintf(stderr, "songbird eval table: %v\n", err)
		return exitError
	}
	t, ds := score.Build(c.cfg, rs, time.Now())
	data := t.JSON()
	if *gw != "" {
		gcfg, err := gwconfig.Load(*gw, os.Getenv)
		if err != nil {
			fmt.Fprintf(stderr, "songbird eval table: gateway config: %v\n", err)
			return exitError
		}
		if _, err := routing.ParseTable(data, gcfg); err != nil {
			fmt.Fprintf(stderr, "songbird eval table: the gateway would refuse this table: %v\n", err)
			return exitError
		}
	}
	if *out == "" {
		*out = filepath.Join(c.cfg.DataDir, "routing-table.json")
	}
	if err := os.WriteFile(*out, data, 0o600); err != nil {
		fmt.Fprintf(stderr, "songbird eval table: %v\n", err)
		return exitError
	}
	for _, d := range ds {
		fmt.Fprintf(stdout, "%-12s %-9s -> %s/%s\n    %s\n", d.Repo, d.Task, d.Target.Backend, d.Target.Model, d.Evidence)
	}
	if *gw != "" {
		fmt.Fprintln(stdout, "the gateway's table loader accepts it")
	}
	fmt.Fprintf(stdout, "wrote %s\n", *out)
	return exitOK
}

func runSelfcheck(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommon("selfcheck", stderr, true)
	limit := c.fs.Int("limit", 5, "tasks per repo and kind")
	if code := c.parse(args); code >= 0 {
		return code
	}
	if code := c.box(); code >= 0 {
		return code
	}
	status := exitOK
	for _, r := range c.repos() {
		man, ts, err := c.layout.LoadTasks(r.Name)
		if err != nil {
			fmt.Fprintf(stderr, "songbird eval selfcheck: %v\n", err)
			return exitError
		}
		eng, err := c.engine(r, man)
		if err != nil {
			fmt.Fprintf(stderr, "songbird eval selfcheck: %v\n", err)
			return exitError
		}
		for _, kind := range config.Kinds {
			sel := selectTasks(ts, kind, "all", *limit, config.ModeOneshot)
			good, bad := 0, 0
			for _, t := range sel {
				right, wrong := selfcheckReplies(t)
				g1, g2 := eng.GradeReply(ctx, t, right), eng.GradeReply(ctx, t, wrong)
				for _, g := range []tasks.Grade{g1, g2} {
					if g.Err != nil {
						fmt.Fprintf(stderr, "songbird eval selfcheck: %s: %v\n", t.ID, g.Err)
						_ = os.RemoveAll(c.layout.Work())
						return exitError
					}
				}
				if g1.Passed {
					good++
				}
				if !g2.Passed {
					bad++
				}
			}
			ok := good == len(sel) && bad == len(sel)
			if !ok {
				status = exitError
			}
			fmt.Fprintf(stdout, "%-12s %-9s original passes %d/%d; wrong answer fails %d/%d  %s\n",
				r.Name, kind, good, len(sel), bad, len(sel), map[bool]string{true: "ok", false: "GRADER PROBLEM"}[ok])
		}
	}
	_ = os.RemoveAll(c.layout.Work())
	return status
}

// selfcheckReplies returns a reply that must pass (the original function,
// or the right letter) and one that must fail (an empty body, or a wrong
// letter), each wrapped the way a model would send it.
func selfcheckReplies(t tasks.Task) (right, wrong string) {
	if t.Kind == "research" {
		w := "A"
		if t.Answer == "A" {
			w = "B"
		}
		return "ANSWER: " + t.Answer, "ANSWER: " + w
	}
	fence := map[string]string{"go": "go", "node": "js"}[t.Lang]
	sig := t.Original
	if i := strings.Index(sig, "{"); i >= 0 {
		// The header up to the body's brace: Go and JS signatures in this
		// repo's units do not contain braces before the body.
		sig = sig[:i]
	}
	empty := sig + "{\n}"
	return "Here is the function:\n```" + fence + "\n" + t.Original + "\n```\n",
		"```" + fence + "\n" + empty + "\n```"
}
