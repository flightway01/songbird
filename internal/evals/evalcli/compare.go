package evalcli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	gwconfig "github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/evals/compare"
	"github.com/flightway01/songbird/internal/evals/config"
	"github.com/flightway01/songbird/internal/evals/model"
	"github.com/flightway01/songbird/internal/evals/score"
	"github.com/flightway01/songbird/internal/evals/tasks"
)

// The two arms' results, kept under DATA_DIR/compare.
const (
	armRouted   = "compare-routed"
	armFrontier = "compare-frontier"
)

// runCompare answers each held-back task two ways, routed through the
// gateway and straight to the frontier target, and compares them paired.
func runCompare(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommon("compare", stderr, true)
	gwPath := c.fs.String("gateway-config", "", "the gateway's config, for prices and where each backend runs (required)")
	epID := c.fs.String("endpoint", "", "endpoint id of the Songbird gateway (default: the first endpoint)")
	kind := c.fs.String("kind", "", "only this kind: build, verify or research")
	limit := c.fs.Int("limit", 0, "at most this many held-back tasks per repo and kind (0: all)")
	out := c.fs.String("out", "", "also write the numbers as JSON to this file")
	tablePath := c.fs.String("table", "", "the routing table the gateway runs, for its generated time (default: DATA_DIR/routing-table.json)")
	fresh := c.fs.Bool("fresh", false, "ignore answers recorded by an earlier compare and ask again")
	mode := c.fs.String("mode", "", "oneshot or loop (default: bars.mode from the config)")
	if code := c.parse(args); code >= 0 {
		return code
	}
	if code := c.checkMode(mode); code >= 0 {
		return code
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "songbird eval compare: "+format+"\n", a...)
		return exitError
	}
	if *gwPath == "" {
		fmt.Fprintln(stderr, "songbird eval compare: --gateway-config is required (prices and where each backend runs)")
		return exitUsage
	}
	if *kind != "" && !slices.Contains(config.Kinds, *kind) {
		fmt.Fprintln(stderr, "songbird eval compare: --kind must be build, verify or research")
		return exitUsage
	}
	if code := c.box(); code >= 0 {
		return code
	}
	gcfg, err := gwconfig.Load(*gwPath, os.Getenv)
	if err != nil {
		return fail("gateway config: %v", err)
	}
	if *epID == "" {
		*epID = c.cfg.Endpoints[0].ID
	}
	routedEP, ok := c.cfg.Endpoint(*epID)
	if !ok {
		return fail("no endpoint %q in the config", *epID)
	}
	fr := c.cfg.Frontier
	frontierEP := routedEP
	if fr.Endpoint != "" {
		frontierEP, _ = c.cfg.Endpoint(fr.Endpoint)
	}
	frontierCall := fr.Call
	if frontierCall == "" {
		frontierCall = fr.Backend + "/" + fr.Model
	}
	frontierTarget := fr.Backend + "/" + fr.Model
	keyOf := func(ep config.Endpoint) (string, error) {
		if ep.KeyEnv == "" {
			return "", nil
		}
		if k := os.Getenv(ep.KeyEnv); k != "" {
			return k, nil
		}
		return "", fmt.Errorf("endpoint %s needs a key in $%s", ep.ID, ep.KeyEnv)
	}
	routedKey, err := keyOf(routedEP)
	if err != nil {
		return fail("%v", err)
	}
	frontierKey, err := keyOf(frontierEP)
	if err != nil {
		return fail("%v", err)
	}

	engines := map[string]*tasks.Engine{}
	commits := map[string]string{}
	var held []tasks.Task
	for _, r := range c.repos() {
		man, ts, err := c.layout.LoadTasks(r.Name)
		if err != nil {
			return fail("%v", err)
		}
		if engines[r.Name], err = c.engine(r, man); err != nil {
			return fail("%v", err)
		}
		commits[r.Name] = man.Source.Commit
		held = append(held, selectTasks(ts, *kind, tasks.SetHeld, *limit, *mode)...)
	}
	if len(held) == 0 {
		return fail("no held-back tasks to compare (build tasks first, and keep held_back_percent above 0)")
	}

	dir := filepath.Join(c.cfg.DataDir, "compare", *mode)
	load := func(arm string) (map[string]tasks.Result, error) {
		got := map[string]tasks.Result{}
		if *fresh {
			return got, nil
		}
		rs, err := readResults(filepath.Join(dir, arm+".jsonl"))
		if err != nil {
			return nil, err
		}
		for _, r := range score.Latest(rs, tasks.SetHeld) {
			got[r.TaskID] = r
		}
		return got, nil
	}
	routed, err := load(armRouted)
	if err != nil {
		return fail("%v", err)
	}
	frontier, err := load(armFrontier)
	if err != nil {
		return fail("%v", err)
	}
	if *fresh {
		_ = os.Remove(filepath.Join(dir, armRouted+".jsonl"))
		_ = os.Remove(filepath.Join(dir, armFrontier+".jsonl"))
	}
	missing := func(have map[string]tasks.Result, ts []tasks.Task) []tasks.Task {
		var out []tasks.Task
		for _, t := range ts {
			if _, ok := have[t.ID]; !ok {
				out = append(out, t)
			}
		}
		return out
	}
	runArm := func(arm, call string, ep config.Endpoint, key string, maxTokens int, timeout gwconfig.Duration, loop config.Loop, hints bool, ts []tasks.Task, into map[string]tasks.Result) error {
		if len(ts) == 0 {
			return nil
		}
		c.logf("%s: %d tasks via %s as %s", arm, len(ts), ep.ID, call)
		o := tasks.RunOptions{
			Model: arm, Call: call, Endpoint: ep.ID,
			Client:  &model.Client{BaseURL: ep.BaseURL, Key: key},
			Timeout: timeout.D(), MaxTokens: maxTokens, Temperature: c.cfg.Run.Temperature,
			CallConcurrency: c.cfg.Run.Concurrency, GradeConcurrency: c.cfg.Sandbox.Concurrency,
			Engines: engines, Out: filepath.Join(dir, arm+".jsonl"), Log: c.logf,
			Mode: *mode, Loop: loop,
		}
		if hints {
			o.Headers = func(t tasks.Task) map[string]string {
				return map[string]string{"x-songbird-repo": t.Repo, "x-songbird-task": t.Kind}
			}
		}
		rs, err := tasks.RunModel(ctx, ts, o)
		if err != nil {
			return err
		}
		for _, r := range rs {
			into[r.TaskID] = r
		}
		return nil
	}
	start := time.Now()
	// Routed first: where each task lands decides whether the frontier arm
	// needs its own call. Routed requests use the run-wide limits; the
	// gateway chooses the model, so no one model's limits apply.
	if err := runArm(armRouted, "songbird", routedEP, routedKey, c.cfg.Run.MaxTokens, c.cfg.Run.Timeout, c.cfg.Run.Loop, true, missing(routed, held), routed); err != nil {
		_ = os.RemoveAll(c.layout.Work())
		return fail("%v", err)
	}
	var needFrontier []tasks.Task
	for _, t := range missing(frontier, held) {
		if r, ok := routed[t.ID]; ok && r.RoutedTo == frontierTarget {
			continue // the routed answer is the frontier's: run once, count for both
		}
		needFrontier = append(needFrontier, t)
	}
	fMax, fTimeout := c.cfg.Limits(fr.MaxTokens, fr.Timeout)
	if err := runArm(armFrontier, frontierCall, frontierEP, frontierKey, fMax, fTimeout, c.cfg.LoopFor(fr.Loop), false, needFrontier, frontier); err != nil {
		_ = os.RemoveAll(c.layout.Work())
		return fail("%v", err)
	}
	_ = os.RemoveAll(c.layout.Work())
	c.logf("done in %s", time.Since(start).Round(time.Second))

	outcome := func(r tasks.Result, target string) compare.Outcome {
		o := compare.Outcome{Passed: r.Passed, Ms: r.ModelMs, Tokens: r.PromptTokens + r.CompletionTokens,
			Target: target, Reason: r.Reason, Recorded: true}
		backend, m, _ := strings.Cut(target, "/")
		if b, ok := gcfg.Backend(backend); ok {
			o.Own = b.Where == gwconfig.WhereOwn
			if p, ok := b.PriceOf(m); ok {
				o.Priced = true
				o.Cost = (float64(r.PromptTokens)*p.InputPerMTok + float64(r.CompletionTokens)*p.OutputPerMTok) / 1e6
			}
		} else if target == "" && r.PromptTokens+r.CompletionTokens == 0 {
			o.Priced = true // no answer, nothing to pay for
		}
		return o
	}
	var pairs []compare.Pair
	for _, t := range held {
		r, ok := routed[t.ID]
		if !ok {
			continue
		}
		p := compare.Pair{Repo: t.Repo, Kind: t.Kind, Task: t.ID, Routed: outcome(r, r.RoutedTo)}
		if f, ok := frontier[t.ID]; ok {
			p.Frontier = outcome(f, frontierTarget)
		} else if r.RoutedTo == frontierTarget {
			p.Frontier, p.Shared = p.Routed, true
		} else {
			continue
		}
		pairs = append(pairs, p)
	}
	groups, overall := compare.Summarise(pairs)
	rep := compare.Report{
		Generated: time.Now().UTC(), Commits: commits,
		Mode:      *mode,
		RoutedVia: routedEP.ID + " as songbird", FrontierVia: frontierEP.ID + " as " + frontierCall,
		Method: compare.Method, CostNote: compare.CostNote, Groups: groups, Overall: overall,
	}
	if *tablePath == "" {
		*tablePath = filepath.Join(c.cfg.DataDir, "routing-table.json")
	}
	if data, err := os.ReadFile(*tablePath); err == nil {
		var t struct {
			Generated time.Time `json:"generated"`
		}
		if json.Unmarshal(data, &t) == nil && !t.Generated.IsZero() {
			rep.Table, rep.TableGenerated = filepath.Base(*tablePath), &t.Generated
		}
	}
	unrouted := 0
	for _, p := range pairs {
		if p.Routed.Target == "" {
			unrouted++
		}
	}
	fmt.Fprint(stdout, compare.Render(rep))
	if unrouted > 0 {
		fmt.Fprintf(stdout, "%d routed answers carried no x-songbird-backend header: is --endpoint the Songbird gateway?\n", unrouted)
	}
	for repo, commit := range commits {
		fmt.Fprintf(stdout, "tasks: %s at commit %.12s\n", repo, commit)
	}
	if rep.TableGenerated != nil {
		fmt.Fprintf(stdout, "routing table: %s generated %s\n", rep.Table, rep.TableGenerated.Format(time.RFC3339))
	}
	if *out != "" {
		if err := os.WriteFile(*out, rep.JSON(), 0o600); err != nil {
			return fail("%v", err)
		}
		fmt.Fprintf(stdout, "wrote %s\n", *out)
	}
	return exitOK
}

// readResults reads a results file; a missing file is no results.
func readResults(path string) ([]tasks.Result, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rs []tasks.Result
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r tasks.Result
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			continue // a line cut short by a crash; the task runs again
		}
		rs = append(rs, r)
	}
	return rs, nil
}
