package tasks

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/evals/config"
	"github.com/flightway01/songbird/internal/evals/model"
	"github.com/flightway01/songbird/internal/evals/sandbox"
)

// gitRepo writes files into a new git repository and commits them.
func gitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	dir := t.TempDir()
	for p, c := range files {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "-A"},
		{"-c", "user.name=evals-test", "-c", "user.email=evals-test@example.invalid", "-c", "commit.gpgsign=false",
			"commit", "-q", "-m", "fixture"},
	} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir
}

// runner is the real sandbox where there is one; the fixtures are trusted,
// so elsewhere the unsafe runner proves the grader just as well.
func runner(t *testing.T) sandbox.Runner {
	t.Helper()
	if runtime.GOOS == "darwin" && os.Getenv("SONGBIRD_IN_SANDBOX") == "" {
		r, err := sandbox.New(sandbox.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	return sandbox.Unsafe{}
}

const nodeSrc = `export function clamp(x, lo, hi) {
  if (x < lo) {
    return lo;
  }
  return x > hi ? hi : x;
}

export function sum(xs) {
  let t = 0;
  for (const x of xs) t += x;
  return t;
}

export function mean(xs) {
  if (xs.length === 0) {
    return 0;
  }
  return sum(xs) / xs.length;
}

export function largest(xs) {
  let m = -Infinity;
  for (const x of xs) if (x > m) m = x;
  return m;
}

export function smallest(xs) {
  let m = Infinity;
  for (const x of xs) if (x < m) m = x;
  return m;
}

export function magnitude(x) {
  if (x < 0) {
    return -x;
  }
  return x;
}
`

const nodeTest = `import { test } from 'node:test';
import assert from 'node:assert/strict';
import { clamp, sum, mean, largest, smallest, magnitude } from '../src/stats.mjs';
test('clamp', () => { assert.equal(clamp(5, 0, 3), 3); assert.equal(clamp(-1, 0, 3), 0); assert.equal(clamp(2, 0, 3), 2); assert.equal(clamp(0, 0, 3), 0); assert.equal(clamp(3, 0, 3), 3); });
test('sum', () => { assert.equal(sum([1, 2, 3]), 6); assert.equal(sum([]), 0); });
test('mean', () => { assert.equal(mean([1, 2, 3]), 2); assert.equal(mean([]), 0); });
test('largest', () => { assert.equal(largest([1, 5, 3]), 5); });
test('smallest', () => { assert.equal(smallest([4, 2, 3]), 2); });
test('magnitude', () => { assert.equal(magnitude(-3), 3); assert.equal(magnitude(3), 3); assert.equal(magnitude(0), 0); });
`

const goSrc = `package stats

// Clamp limits x to [lo, hi].
func Clamp(x, lo, hi int) int {
	if x < lo {
		return lo
	}
	if x > hi {
		return hi
	}
	return x
}

// Sum adds xs.
func Sum(xs []int) int {
	t := 0
	for _, x := range xs {
		t += x
	}
	return t
}

// Mean is the integer mean, 0 for no values.
func Mean(xs []int) int {
	if len(xs) == 0 {
		return 0
	}
	return Sum(xs) / len(xs)
}

// Largest is the biggest value.
func Largest(xs []int) int {
	m := xs[0]
	for _, x := range xs {
		if x > m {
			m = x
		}
	}
	return m
}

// Smallest is the smallest value.
func Smallest(xs []int) int {
	m := xs[0]
	for _, x := range xs {
		if x < m {
			m = x
		}
	}
	return m
}
`

const goTest = `package stats

import "testing"

func TestAll(t *testing.T) {
	if Clamp(5, 0, 3) != 3 || Clamp(-1, 0, 3) != 0 || Clamp(2, 0, 3) != 2 || Clamp(0, 0, 3) != 0 || Clamp(3, 0, 3) != 3 {
		t.Error("Clamp")
	}
	if Sum([]int{1, 2, 3}) != 6 || Sum(nil) != 0 {
		t.Error("Sum")
	}
	if Mean([]int{1, 2, 3}) != 2 || Mean(nil) != 0 {
		t.Error("Mean")
	}
	if Largest([]int{1, 5, 3}) != 5 || Smallest([]int{4, 2, 3}) != 2 {
		t.Error("Largest/Smallest")
	}
}
`

func build(t *testing.T, lang string, files map[string]string) (*Engine, []Task, Manifest) {
	t.Helper()
	dir := gitRepo(t, files)
	l := Layout{Dir: t.TempDir()}
	r := runner(t)
	m, ts, err := Build(context.Background(), l, BuildOptions{
		Repo: config.Repo{Name: "fixture", Path: dir, Lang: lang, MaxResearch: 10},
		Seed: 7, HeldBackPercent: 30, Runner: r, TestTimeout: 2 * time.Minute, Concurrency: 2,
		Log: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.SaveTasks(m, ts); err != nil {
		t.Fatal(err)
	}
	m2, ts2, err := l.LoadTasks("fixture")
	if err != nil || len(ts2) != len(ts) || m2.Source.Tree != m.Source.Tree {
		t.Fatalf("reload: %v %d/%d", err, len(ts2), len(ts))
	}
	ad, _ := Adapter(lang)
	return &Engine{Layout: l, Runner: r, Adapter: ad, Repo: "fixture", Tree: m.Source.Tree, TestTimeout: 2 * time.Minute}, ts, m
}

// checkBaselines is the grader's proof: the committed function scores 100%,
// an empty body and a wrong body score 0%, and research answers are graded
// on the letter.
func checkBaselines(t *testing.T, e *Engine, ts []Task, fence string, wrongBody string) {
	t.Helper()
	ctx := context.Background()
	kinds := map[string]int{}
	for _, task := range ts {
		kinds[task.Kind]++
		if task.Kind == "research" {
			wrong := "A"
			if task.Answer == "A" {
				wrong = "B"
			}
			if g := e.GradeReply(ctx, task, "Thinking...\nANSWER: "+task.Answer); !g.Passed {
				t.Errorf("%s: right letter failed: %s", task.ID, g)
			}
			if g := e.GradeReply(ctx, task, "ANSWER: "+wrong); g.Passed || g.Reason != "wrong-answer" {
				t.Errorf("%s: wrong letter: %s", task.ID, g)
			}
			continue
		}
		if g := e.GradeReply(ctx, task, "Here it is:\n```"+fence+"\n"+task.Original+"\n```\nThis restores it."); !g.Passed {
			t.Errorf("%s %s: original failed: %s\n%s", task.Kind, task.Unit.Name, g, g.Output)
		}
		header := task.Original[:strings.Index(task.Original, "{")]
		if g := e.GradeReply(ctx, task, "```"+fence+"\n"+header+"{\n}\n```"); g.Passed {
			t.Errorf("%s %s: empty body passed", task.Kind, task.Unit.Name)
		}
		if g := e.GradeReply(ctx, task, "```"+fence+"\n"+header+"{\n"+wrongBody+"\n}\n```"); g.Passed {
			t.Errorf("%s %s: wrong body passed", task.Kind, task.Unit.Name)
		}
		if g := e.GradeReply(ctx, task, "I am not sure what to do here."); g.Passed || g.Reason != "no-code" {
			t.Errorf("%s: prose: %s", task.ID, g)
		}
	}
	if kinds["build"] == 0 || kinds["verify"] == 0 || kinds["research"] == 0 {
		t.Fatalf("expected every kind, got %v", kinds)
	}
	t.Logf("baselines held on %v", kinds)
}

func TestNodeBuildAndBaselines(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not found")
	}
	e, ts, m := build(t, "node", map[string]string{
		"package.json":        `{"type":"module","scripts":{"test":"node --test"}}`,
		"src/stats.mjs":       nodeSrc,
		"test/stats.test.mjs": nodeTest,
	})
	if m.Units != 6 || m.Kept["build"] != 6 {
		t.Fatalf("manifest: %+v", m)
	}
	checkBaselines(t, e, ts, "js", "  return 12345;")
}

func TestGoBuildAndBaselines(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the standard library into a fresh cache")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not found")
	}
	e, ts, m := build(t, "go", map[string]string{
		"go.mod":              "module example.com/stats\n\ngo 1.22\n",
		"stats/stats.go":      goSrc,
		"stats/stats_test.go": goTest,
	})
	if m.Units != 5 || m.Kept["build"] != 5 {
		t.Fatalf("manifest: %+v", m)
	}
	checkBaselines(t, e, ts, "go", "\treturn 12345")
	// Loop mode starts from the blanked file, never the grader's stub,
	// which keeps the original body after an early return.
	for _, task := range ts {
		if task.Kind != "build" {
			continue
		}
		body := strings.TrimSpace(task.Original[strings.Index(task.Original, "{")+1 : strings.LastIndex(task.Original, "}")])
		if !strings.Contains(task.Base, body) {
			continue
		}
		var got string
		lo := e.RunLoop(context.Background(), task, &script{steps: []func([]model.Message) model.Message{
			callTool("read_file", map[string]any{"path": task.Unit.File}),
			func(msgs []model.Message) model.Message { got = lastTool(msgs); return say("done")(msgs) }}}, "m", loopLim, 0, nil, nil)
		fn := got[strings.Index(got, "func "+task.Unit.Name+"("):]
		fn = fn[:strings.Index(fn, "  }\n")]
		if strings.Contains(fn, "return") || !strings.Contains(fn, "TODO") || lo.Passed {
			t.Errorf("%s: the loop showed the original body: %+v", task.Unit.Name, lo)
		}
	}
}

func TestIDsAndSplit(t *testing.T) {
	src := Source{Commit: "c", Tree: "t"}
	a := TaskID("build", src, "r", "f#F", 1)
	if a != TaskID("build", src, "r", "f#F", 1) || a == TaskID("build", src, "r", "f#F", 2) || !strings.HasPrefix(a, "build-") {
		t.Fatal("ids are not deterministic or not seed-dependent")
	}
	held := 0
	for i := range 1000 {
		if SetFor(TaskID("build", src, "r", string(rune(i)), 1), 1, 30) == SetHeld {
			held++
		}
	}
	if held < 240 || held > 360 {
		t.Fatalf("held back %d of 1000 at 30%%", held)
	}
	if SetFor(a, 1, 0) != SetTuning {
		t.Fatal("0% held back")
	}
}

func TestExcerpt(t *testing.T) {
	var lines []string
	for i := range 1000 {
		lines = append(lines, "line")
		if i == 500 {
			lines = append(lines, "MARK")
		}
	}
	got := excerpt(strings.Join(lines, "\n"), "MARK")
	if !strings.Contains(got, "MARK") || !strings.Contains(got, "lines omitted") || strings.Count(got, "\n") > 2*windowLines+headerLines+10 {
		t.Fatalf("excerpt has %d lines", strings.Count(got, "\n"))
	}
	if excerpt("short", "x") != "short" {
		t.Fatal("short file changed")
	}
}

func TestKeepFunc(t *testing.T) {
	keep := keepFunc([]string{"internal/evals/**", "./site/", "tools*"})
	for p, want := range map[string]bool{"internal/evals/x.go": false, "site/a.js": false, "tools/x": false, "internal/x.go": true} {
		if keep(p) != want {
			t.Errorf("keep(%q) != %v", p, want)
		}
	}
}

// brokenRunner fails the way a sandbox or setup problem does: the command
// never runs.
type brokenRunner struct{}

func (brokenRunner) Name() string { return "broken" }
func (brokenRunner) Run(context.Context, sandbox.Spec) sandbox.Result {
	return sandbox.Result{Err: errors.New("sandbox refused to run the command: profile rejected"), ExitCode: -1}
}

func TestSetupErrorsStopTheBuildAndTheRun(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not found")
	}
	files := map[string]string{"src/stats.mjs": nodeSrc, "test/stats.test.mjs": nodeTest}
	dir := gitRepo(t, files)
	l := Layout{Dir: t.TempDir()}
	opts := BuildOptions{Repo: config.Repo{Name: "fixture", Path: dir, Lang: "node"}, Seed: 1,
		Runner: brokenRunner{}, TestTimeout: time.Minute}
	_, ts, err := Build(context.Background(), l, opts)
	if err == nil || !strings.Contains(err.Error(), "not a test failure") || !strings.Contains(err.Error(), "profile rejected") {
		t.Fatalf("build with a broken sandbox: err=%v, %d tasks", err, len(ts))
	}

	// A relative data directory is refused, not reported as failing tests.
	opts.Runner = runner(t)
	if _, _, err := Build(context.Background(), Layout{Dir: "relative-data"}, opts); err == nil ||
		!strings.Contains(err.Error(), "not an absolute path") {
		t.Fatalf("relative data dir: %v", err)
	}

	// The same fault during a model run stops the run.
	m, ts, err := Build(context.Background(), l, opts)
	if err != nil {
		t.Fatal(err)
	}
	ad, _ := Adapter("node")
	eng := &Engine{Layout: l, Runner: brokenRunner{}, Adapter: ad, Repo: "fixture", Tree: m.Source.Tree, TestTimeout: time.Minute}
	var code []Task
	for _, task := range ts {
		if task.Kind == "build" {
			code = append(code, task)
			break
		}
	}
	_, err = RunModel(context.Background(), code, RunOptions{Model: "m", Client: fixedReply("```js\n" + code[0].Original + "\n```"),
		Engines: map[string]*Engine{"fixture": eng}, Out: filepath.Join(l.Dir, "results", "m.jsonl")})
	if err == nil || !strings.Contains(err.Error(), "profile rejected") {
		t.Fatalf("run with a broken sandbox: %v", err)
	}
	if rs, _ := l.LoadResults("m"); len(rs) != 0 {
		t.Fatalf("%d results were recorded for a run the engine could not grade", len(rs))
	}
}

type fixedReply string

func (f fixedReply) Chat(context.Context, model.Request) (model.Reply, error) {
	return model.Reply{Text: string(f), Total: time.Millisecond}, nil
}

// Tests that need loopback are skipped with a reason that says so, apart
// from tests that really fail; allow_loopback (a loopback runner) keeps them.
func TestNetworkNeedingTestsAreNamed(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Getenv("SONGBIRD_IN_SANDBOX") != "" {
		t.Skip("needs the macOS sandbox")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not found")
	}
	files := map[string]string{
		"src/stats.mjs":       nodeSrc,
		"test/stats.test.mjs": nodeTest,
		"test/net.test.mjs": `import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { sum } from '../src/stats.mjs';
test('serves', async () => {
  const srv = createServer((q, s) => s.end(String(sum([1, 2]))));
  await new Promise((ok, bad) => { srv.once('error', bad); srv.listen(0, '127.0.0.1', ok); });
  const r = await fetch('http://127.0.0.1:' + srv.address().port + '/');
  assert.equal(await r.text(), '3');
  srv.close();
});
`,
		"test/broken.test.mjs": `import { test } from 'node:test';
import assert from 'node:assert/strict';
import { magnitude } from '../src/stats.mjs';
test('wrong on purpose', () => { assert.equal(magnitude(-1), 2); });
`,
	}
	dir := gitRepo(t, files)
	strict, _ := sandbox.New(sandbox.Options{})
	loop, _ := sandbox.New(sandbox.Options{AllowLoopback: true})
	ad, _ := Adapter("node")
	l := Layout{Dir: t.TempDir()}
	src, _ := Resolve(dir)
	if err := Extract(dir, src, l.Snapshot("fixture", src.Tree)); err != nil {
		t.Fatal(err)
	}
	eng := &Engine{Layout: l, Runner: strict, Adapter: ad, Repo: "fixture", Tree: src.Tree, TestTimeout: time.Minute}
	for target, want := range map[string]string{
		"test/stats.test.mjs":  "",
		"test/net.test.mjs":    WhyNetwork,
		"test/broken.test.mjs": WhyFail,
	} {
		ok, why, _, err := baseline(context.Background(), eng, loop, target)
		if err != nil || ok != (want == "") || why != want {
			t.Errorf("%s: ok=%v why=%q err=%v, want %q", target, ok, why, err, want)
		}
	}
	eng.Runner = loop
	if ok, why, _, _ := baseline(context.Background(), eng, nil, "test/net.test.mjs"); !ok {
		t.Errorf("with loopback allowed: %s", why)
	}
}

func TestRunLimit(t *testing.T) {
	if RunLimit(time.Second, 2*time.Minute) != 25*time.Second || RunLimit(time.Minute, 2*time.Minute) != 2*time.Minute {
		t.Fatal("RunLimit")
	}
}
