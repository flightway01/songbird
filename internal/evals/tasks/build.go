package tasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/flightway01/songbird/internal/evals/config"
	"github.com/flightway01/songbird/internal/evals/lang"
	"github.com/flightway01/songbird/internal/evals/sandbox"
)

// BuildOptions configure Build.
type BuildOptions struct {
	Repo            config.Repo
	Seed            int64
	HeldBackPercent int
	Runner          sandbox.Runner
	TestTimeout     time.Duration
	OutputCap       int
	Concurrency     int
	// MaxMutants is how many mutants are tried per unit before giving up.
	MaxMutants int
	// Diagnose, when set, is a runner that allows loopback. A baseline that
	// fails in the real sandbox is run again with it (the repo's own code
	// only), so the skip can say the tests need network access rather than
	// that they fail.
	Diagnose sandbox.Runner
	// Log gets progress lines. They never hold code.
	Log func(format string, args ...any)
}

// Defaults for a repo's caps.
const (
	DefaultMaxUnits    = 80
	DefaultMaxResearch = 60
)

// rngFor is a generator seeded by the seed and a label, so each use draws
// the same numbers whatever ran before it.
func rngFor(seed int64, label string) *rand.Rand {
	h := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s", seed, label)))
	return rand.New(rand.NewPCG(binary.BigEndian.Uint64(h[:8]), binary.BigEndian.Uint64(h[8:16])))
}

// keepFunc returns whether a repo-relative file is in scope.
func keepFunc(exclude []string) func(string) bool {
	var prefixes []string
	for _, e := range exclude {
		e = strings.TrimSuffix(strings.TrimSuffix(e, "**"), "*")
		e = strings.TrimPrefix(e, "./")
		if e != "" {
			prefixes = append(prefixes, e)
		}
	}
	return func(file string) bool {
		for _, p := range prefixes {
			if strings.HasPrefix(file, p) {
				return false
			}
		}
		return true
	}
}

// Build extracts the repo's committed tree, finds units, verifies each
// candidate task by running the repo's tests in the sandbox, and builds
// research questions. It returns the manifest and the kept tasks; the
// caller saves them.
func Build(ctx context.Context, l Layout, o BuildOptions) (Manifest, []Task, error) {
	logf := o.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if !filepath.IsAbs(l.Dir) {
		return Manifest{}, nil, fmt.Errorf("data directory %q is not an absolute path", l.Dir)
	}
	ad, err := Adapter(o.Repo.Lang)
	if err != nil {
		return Manifest{}, nil, err
	}
	src, err := Resolve(o.Repo.Path)
	if err != nil {
		return Manifest{}, nil, err
	}
	m := Manifest{Repo: o.Repo.Name, Lang: o.Repo.Lang, Source: src, Seed: o.Seed, Built: time.Now().UTC(),
		Sandbox: o.Runner.Name(), Kept: map[string]int{}, Skipped: map[string]int{}}
	snap := l.Snapshot(o.Repo.Name, src.Tree)
	if _, err := os.Stat(snap); err != nil {
		_ = os.RemoveAll(snap)
		if err := Extract(o.Repo.Path, src, snap); err != nil {
			_ = os.RemoveAll(snap)
			return m, nil, fmt.Errorf("extract %s: %w", o.Repo.Name, err)
		}
	}
	logf("%s: commit %s, tree %s", o.Repo.Name, short(src.Commit), short(src.Tree))

	keep := keepFunc(o.Repo.Exclude)
	all, skips, err := ad.Units(snap)
	if err != nil {
		return m, nil, err
	}
	var units []lang.Unit
	for _, u := range all {
		if keep(u.File) {
			units = append(units, u)
		} else {
			skips.Add("excluded by config")
		}
	}
	m.Units = len(units)
	for k, v := range skips {
		m.Skipped["unit: "+k] += v
	}
	logf("%s: %d units found; skipped: %s", o.Repo.Name, m.Units, skips)
	eng := &Engine{Layout: l, Runner: o.Runner, Adapter: ad, Repo: o.Repo.Name, Tree: src.Tree,
		TestTimeout: o.TestTimeout, OutputCap: o.OutputCap}

	// Baselines: every test target must pass twice on the clean tree, in
	// the sandbox. These runs (the repo's own code only) fill the warm cache.
	parts := map[string]bool{}
	for _, u := range units {
		for _, p := range strings.Fields(u.Target) {
			parts[p] = true
		}
	}
	order := make([]string, 0, len(parts))
	for p := range parts {
		order = append(order, p)
	}
	slices.Sort(order)
	good := map[string]bool{}
	why := map[string]string{}
	tookBy := map[string]time.Duration{}
	for _, p := range order {
		ok, reason, took, err := baseline(ctx, eng, o.Diagnose, p)
		if err != nil {
			return m, nil, err
		}
		good[p], why[p], tookBy[p] = ok, reason, took
		status := "passes"
		if !ok {
			status = "skipped: " + reason
		}
		logf("%s: baseline %s %s", o.Repo.Name, p, status)
	}
	var ready []lang.Unit
	for _, u := range units {
		var t []string
		for _, p := range strings.Fields(u.Target) {
			if good[p] {
				t = append(t, p)
			}
		}
		if len(t) == 0 {
			m.Skipped["unit: "+why[strings.Fields(u.Target)[0]]]++
			continue
		}
		u.Target = strings.Join(t, " ")
		var sum time.Duration
		for _, p := range t {
			sum += tookBy[p]
		}
		u.TimeoutMs = RunLimit(sum, o.TestTimeout).Milliseconds()
		ready = append(ready, u)
	}

	// Only now, among units whose tests run, choose up to the cap.
	rng := rngFor(o.Seed, "units:"+o.Repo.Name)
	slices.SortFunc(ready, func(a, b lang.Unit) int { return strings.Compare(a.ID, b.ID) })
	rng.Shuffle(len(ready), func(i, j int) { ready[i], ready[j] = ready[j], ready[i] })
	maxUnits := o.Repo.MaxUnits
	if maxUnits <= 0 {
		maxUnits = DefaultMaxUnits
	}
	if len(ready) > maxUnits {
		m.Skipped["unit: over the max_units cap"] += len(ready) - maxUnits
		ready = ready[:maxUnits]
	}
	m.Tried = len(ready)
	logf("%s: %d units to verify", o.Repo.Name, len(ready))

	type outcome struct {
		tasks []Task
		skips []string
	}
	results := make([]outcome, len(ready))
	conc := max(1, o.Concurrency)
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	var mu sync.Mutex
	done := 0
	var firstErr error
	uctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for i, u := range ready {
		sem <- struct{}{}
		if uctx.Err() != nil {
			<-sem
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			ts, sk, err := verifyUnit(uctx, eng, ad, src, o, u)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				cancel()
				return
			}
			results[i] = outcome{ts, sk}
			mu.Lock()
			done++
			logf("%s: %d/%d %s: kept %d, %s", o.Repo.Name, done, len(ready), u.ID, len(ts), strings.Join(sk, "; "))
			mu.Unlock()
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return m, nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return m, nil, err
	}
	var out []Task
	for _, r := range results {
		out = append(out, r.tasks...)
		for _, s := range r.skips {
			m.Skipped[s]++
		}
	}

	// Research questions, answered from the syntax tree.
	idx, err := ad.Index(snap)
	if err != nil {
		return m, nil, err
	}
	maxR := o.Repo.MaxResearch
	if maxR <= 0 {
		maxR = DefaultMaxResearch
	}
	qs, rejected := research(idx, rngFor(o.Seed, "research:"+o.Repo.Name), maxR, keep)
	if rejected > 0 {
		m.Skipped["research: no unique answer with three distinct wrong options"] += rejected
	}
	lines, err := textLines(snap)
	if err != nil {
		return m, nil, err
	}
	for _, q := range qs {
		id := TaskID("research", src, o.Repo.Name, q.key, o.Seed)
		t := Task{
			ID: id, Repo: o.Repo.Name, Commit: src.Commit, Tree: src.Tree, Lang: o.Repo.Lang, Kind: "research",
			Seed: o.Seed, Question: q.kind, Choices: q.choices, Answer: string(rune('A' + q.answer)),
			Prompt: researchPrompt(ad.Fence(), q.text, q.context, q.choices),
		}
		if q.fileGives() {
			m.Skipped["research (one-shot, kept): the option labels' file names give the answer"]++
		}
		if oneSearch(q, lines) {
			t.OneSearch = true
			m.Skipped["research (loop mode): one search for the subject answers it"]++
		} else {
			// Loop options are bare names: in the one-shot labels the file
			// names alone often point at the answer.
			var bare []string
			for _, id := range q.optIdent {
				bare = append(bare, "`"+id+"`")
			}
			t.LoopPrompt = loopResearchPrompt(q.loopText, bare)
		}
		out = append(out, t)
	}
	for i := range out {
		out[i].Set = SetFor(out[i].ID, o.Seed, o.HeldBackPercent)
		m.Kept[out[i].Kind]++
	}
	return m, out, nil
}

// textLines reads every line of the snapshot's text files, as the search
// tool sees them.
func textLines(snap string) ([]string, error) {
	root, err := os.OpenRoot(snap)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	tb := &toolbox{root: root}
	var lines []string
	err = tb.walk(".", func(p string) bool {
		b, err := tb.readFile(p)
		if err == nil && bytes.IndexByte(b[:min(len(b), 8000)], 0) < 0 {
			lines = append(lines, strings.Split(string(b), "\n")...)
		}
		return true
	})
	return lines, err
}

// Skip reasons for a test target whose baseline does not hold.
const (
	WhyNetwork = "its tests need network access the sandbox denies (allow_loopback would include them)"
	WhyTimeout = "its tests time out in the sandbox"
	WhyFlaky   = "its tests pass, then fail, on the clean tree"
	WhyFail    = "its tests fail on the clean tree in the sandbox, loopback allowed or not"
)

// baseline runs a test target twice on the clean tree. An error is the
// engine's own fault (sandbox, copy, toolchain) and must stop the build.
// RunLimit is the wall-clock limit for one test run of code under test,
// from how long a warm run took on the clean tree: generous, but a stub or
// mutant that makes the tests hang costs seconds, not the full timeout.
func RunLimit(baseline, ceiling time.Duration) time.Duration {
	d := 5*baseline + 20*time.Second
	if ceiling > 0 && d > ceiling {
		d = ceiling
	}
	return d
}

func baseline(ctx context.Context, eng *Engine, diagnose sandbox.Runner, target string) (bool, string, time.Duration, error) {
	u := lang.Unit{Target: target}
	r1 := eng.runTests(ctx, u, "", nil, true)
	if r1.Err != nil {
		return false, "", 0, fmt.Errorf("baseline of %s could not run (a sandbox or setup problem, not a test failure): %w", target, r1.Err)
	}
	if r1.Passed {
		r2 := eng.RunTests(ctx, u, "", nil)
		if r2.Err != nil {
			return false, "", 0, fmt.Errorf("baseline of %s could not run (a sandbox or setup problem, not a test failure): %w", target, r2.Err)
		}
		if r2.Passed {
			return true, "", r2.Duration, nil
		}
		return false, WhyFlaky, 0, nil
	}
	if diagnose != nil {
		d := *eng
		d.Runner = diagnose
		if r := d.RunTests(ctx, u, "", nil); r.Err == nil && r.Passed {
			return false, WhyNetwork, 0, nil
		}
	}
	if r1.TimedOut {
		return false, WhyTimeout, 0, nil
	}
	return false, WhyFail, 0, nil
}

// verifyUnit makes a build task and a verify task for u, keeping each only
// if the tests prove it: they fail with the body stubbed, and fail with the
// mutant in place, and in neither case because the code did not compile.
func verifyUnit(ctx context.Context, e *Engine, ad lang.Adapter, src Source, o BuildOptions, u lang.Unit) ([]Task, []string, error) {
	var out []Task
	var skips []string
	raw, err := os.ReadFile(filepath.Join(e.Layout.Snapshot(e.Repo, e.Tree), filepath.FromSlash(u.File)))
	if err != nil {
		return nil, nil, err
	}
	orig, err := ad.Func(raw, u)
	if err != nil {
		return nil, nil, err
	}
	base := Task{Repo: e.Repo, Commit: src.Commit, Tree: src.Tree, Lang: ad.Name(), Seed: o.Seed, Unit: u, Original: orig}

	// Build.
	stub, err1 := ad.Stub(raw, u)
	blank, err2 := ad.Blank(raw, u)
	switch {
	case err1 != nil || err2 != nil:
		skips = append(skips, "build: could not make a stub")
	default:
		tr := e.RunTests(ctx, u, u.File, stub)
		switch {
		case tr.Err != nil:
			return nil, nil, setupErr(u, tr.Err)
		case tr.Passed:
			skips = append(skips, "build: tests still pass with the body stubbed")
		case tr.LoadFailed:
			skips = append(skips, "build: stub does not compile")
		default:
			t := base
			t.Kind = "build"
			t.ID = TaskID("build", src, e.Repo, u.ID, o.Seed)
			t.Base = string(stub)
			t.Prompt = buildPrompt(ad, u, string(blank))
			out = append(out, t)
		}
	}

	// Verify.
	ms, err := ad.Mutants(raw, u)
	if err != nil || len(ms) == 0 {
		return out, append(skips, "verify: no place to mutate"), nil
	}
	rng := rngFor(o.Seed, "mutants:"+u.ID)
	rng.Shuffle(len(ms), func(i, j int) { ms[i], ms[j] = ms[j], ms[i] })
	tries := o.MaxMutants
	if tries <= 0 {
		tries = 4
	}
	mark, _, _ := strings.Cut(orig, "\n")
	for i, mu := range ms {
		if i == tries {
			return out, append(skips, "verify: no mutant made the tests fail"), nil
		}
		mutated := mu.Apply(raw)
		tr := e.RunTests(ctx, u, u.File, mutated)
		if tr.Err != nil {
			return nil, nil, setupErr(u, tr.Err)
		}
		if tr.Passed || tr.LoadFailed {
			continue
		}
		t := base
		t.Kind = "verify"
		t.ID = TaskID("verify", src, e.Repo, fmt.Sprintf("%s|%d|%s", u.ID, mu.Offset, mu.With), o.Seed)
		t.Base = string(mutated)
		t.Mutation = mu.Desc
		t.Prompt = verifyPrompt(ad, u, string(mutated), mark)
		return append(out, t), skips, nil
	}
	return out, append(skips, "verify: no mutant made the tests fail"), nil
}

func setupErr(u lang.Unit, err error) error {
	return fmt.Errorf("tests for %s could not run (a sandbox or setup problem, not a test failure): %w", u.ID, err)
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
